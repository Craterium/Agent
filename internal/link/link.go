// Package link keeps the agent connected to the panel and runs what the panel
// asks for on this node's server runtime (github.com/Craterium/Craterium/pkg/serverrt,
// the same code the panel runs for its own local node).
package link

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/Craterium/Craterium/pkg/backupfs"
	"github.com/Craterium/Craterium/pkg/fileops"
	"github.com/Craterium/Craterium/pkg/hostinfo"
	"github.com/Craterium/Craterium/pkg/nodeapi"
	"github.com/Craterium/Craterium/pkg/progress"
	"github.com/Craterium/Craterium/pkg/protocol"
	"github.com/Craterium/Craterium/pkg/serverdb"
	"github.com/Craterium/Craterium/pkg/serverrt"
	"github.com/Craterium/Craterium/pkg/sftpd"
)

const (
	dialTimeout  = 15 * time.Second
	pingEvery    = 30 * time.Second
	metricsEvery = 10 * time.Second
	maxFrame     = 4 << 20
	// events queued while the panel is slow; the runtime waits when it is full
	eventQueue = 8192
)

// Link is the agent's connection to the panel.
type Link struct {
	panel   *url.URL
	token   string
	version string
	dataDir string
	rt      *serverrt.Manager
	disk    backupfs.Disk // <data_dir>/backups/<server id>
	db      *serverdb.Manager
	log     *slog.Logger

	events chan queued

	// OnUpdate answers agent.update (set by main); nil: updates are off
	OnUpdate func(ctx context.Context, in nodeapi.AgentUpdate) (nodeapi.AgentUpdateResult, error)

	mu       sync.Mutex
	peer     *protocol.Peer
	apiURL   string
	specs    map[string]*serverrt.Server // last known spec per server
	restored bool                        // the runtime was restored once
	pending  map[string]nodeapi.InstallResult
}

type queued struct {
	id string
	ev serverrt.Event
}

// New prepares a link. Call Store() for the runtime before creating it, and
// Run to connect.
func New(panelURL, token, version, dataDir string, log *slog.Logger) (*Link, error) {
	u, err := url.Parse(panelURL)
	if err != nil {
		return nil, err
	}
	return &Link{
		panel: u, token: token, version: version, dataDir: dataDir, log: log,
		events: make(chan queued, eventQueue), specs: map[string]*serverrt.Server{}, pending: map[string]nodeapi.InstallResult{},
	}, nil
}

// SetRuntime wires the server runtime; its events go to the panel.
func (l *Link) SetRuntime(rt *serverrt.Manager) {
	l.rt = rt
	// each server's own MariaDB (opt-in): started before its server, dumped
	// into its backups
	l.db = serverdb.New(l.dataDir, rt.Docker, l.log)
	rt.SetBeforeStart(l.db.BeforeStart)
	l.disk = backupfs.Disk{Root: filepath.Join(l.dataDir, "backups"), ServerDir: rt.Dir, DB: l.db}
	rt.SetListener(func(id string, ev serverrt.Event) { l.events <- queued{id, ev} })
}

// APIURL is the Craterium API the panel told the agent to use.
func (l *Link) APIURL(context.Context) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.apiURL
}

// Run connects and reconnects until ctx ends.
func (l *Link) Run(ctx context.Context) {
	go l.forward(ctx)
	go l.metrics(ctx)
	backoff := time.Second
	for ctx.Err() == nil {
		start := time.Now()
		err := l.session(ctx)
		if ctx.Err() != nil {
			return
		}
		if time.Since(start) > time.Minute {
			backoff = time.Second
		}
		wait := backoff + rand.N(backoff/2+1)
		l.log.Warn("disconnected from the panel, retrying", "err", err, "in", wait.Round(time.Second))
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		backoff = min(backoff*2, time.Minute)
	}
}

func (l *Link) wsURL(path string) string {
	u := *l.panel
	u.Scheme = map[string]string{"https": "wss", "http": "ws"}[u.Scheme]
	u.Path = strings.TrimRight(u.Path, "/") + path
	return u.String()
}

func (l *Link) dial(ctx context.Context, rawURL string) (*websocket.Conn, error) {
	dctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	ws, res, err := websocket.Dial(dctx, rawURL, &websocket.DialOptions{
		HTTPHeader:   http.Header{"Authorization": {"Bearer " + l.token}},
		Subprotocols: []string{protocol.SubProtocol},
	})
	if err != nil {
		if res != nil && res.StatusCode == http.StatusUnauthorized {
			return nil, errors.New("the panel does not know this node token (was the node deleted or its token rotated?)")
		}
		return nil, err
	}
	ws.SetReadLimit(maxFrame)
	return ws, nil
}

// session runs one connection until it ends.
func (l *Link) session(ctx context.Context) error {
	ws, err := l.dial(ctx, l.wsURL(protocol.ConnectPath))
	if err != nil {
		return err
	}
	defer ws.CloseNow()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// hello, welcome
	hello := hostinfo.Describe(ctx, l.version, l.dataDir)
	hello.Features = []string{nodeapi.FeatureSFTP, nodeapi.FeatureBackupStore, nodeapi.FeatureBackupBrowse}
	env, _ := protocol.New(protocol.TypeHello, "", hello)
	hctx, hcancel := context.WithTimeout(ctx, dialTimeout)
	defer hcancel()
	if err := wsjson.Write(hctx, ws, env); err != nil {
		return err
	}
	var reply protocol.Envelope
	if err := wsjson.Read(hctx, ws, &reply); err != nil {
		return fmt.Errorf("waiting for welcome: %w", err)
	}
	switch reply.Type {
	case protocol.TypeWelcome:
		var w protocol.Welcome
		_ = reply.Decode(&w)
		l.log.Info("connected to the panel", "node", w.NodeName, "panel_version", w.PanelVersion)
	case protocol.TypeError:
		var e protocol.Error
		_ = reply.Decode(&e)
		return fmt.Errorf("the panel refused the connection: %s", e.Message)
	default:
		return fmt.Errorf("unexpected %q instead of welcome", reply.Type)
	}

	p := protocol.NewPeer(ws)
	l.handlers(p)
	go l.keepalive(ctx, ws, cancel)
	l.mu.Lock()
	l.peer = p
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		if l.peer == p {
			l.peer = nil
		}
		l.mu.Unlock()
	}()
	return p.Run(ctx)
}

func (l *Link) keepalive(ctx context.Context, ws *websocket.Conn, cancel func()) {
	t := time.NewTicker(pingEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			pctx, pcancel := context.WithTimeout(ctx, 15*time.Second)
			err := ws.Ping(pctx)
			pcancel()
			if err != nil {
				l.log.Warn("the panel stopped answering", "err", err)
				ws.Close(websocket.StatusGoingAway, "ping timeout")
				cancel()
				return
			}
		}
	}
}

// notify sends a notification if connected; otherwise it is dropped.
func (l *Link) notify(typ string, data any) bool {
	l.mu.Lock()
	p := l.peer
	l.mu.Unlock()
	if p == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return p.Notify(ctx, typ, data) == nil
}

// forward sends the runtime's events to the panel in order.
func (l *Link) forward(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case q := <-l.events:
			e := nodeapi.Event{ID: q.id, Event: q.ev}
			if q.ev.Type == "state" {
				_, at := l.rt.Status(q.id)
				if !at.IsZero() {
					e.StartedAt = at.Unix()
				}
				e.CanCommand = l.rt.CanCommand(q.id)
				e.ProxyProtocol = l.rt.ProxyProtocol(q.id)
			}
			l.notify(nodeapi.NotifyEvent, e)
		}
	}
}

func (l *Link) metrics(ctx context.Context) {
	s := hostinfo.NewSampler(l.dataDir)
	t := time.NewTicker(metricsEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			u := s.Sample()
			m := nodeapi.Metrics{At: now.Unix(), CPU: u.CPU, MemUsed: u.MemUsed, MemTotal: u.MemTotal, DiskUsed: u.DiskUsed, DiskTotal: u.DiskTotal}
			if l.rt != nil {
				m.Servers = l.rt.SampleUsage(ctx) // per-server CPU and RAM for the server charts
			}
			l.notify(nodeapi.NotifyMetrics, m)
		}
	}
}

// ---- serverrt.Store: install results go to the panel ----

// Store returns the install-result sink for serverrt.New.
func (l *Link) Store() serverrt.Store { return store{l} }

type store struct{ l *Link }

func (s store) SetInstallResult(_ context.Context, id, state, errMsg, mcVersion, build string, javaMajor int, launch string) error {
	s.l.report(nodeapi.InstallResult{ID: id, State: state, Error: errMsg, MCVersion: mcVersion, Build: build, JavaMajor: javaMajor, Launch: launch})
	return nil
}

func (s store) SetInstallState(_ context.Context, id, state string) error {
	s.l.report(nodeapi.InstallResult{ID: id, State: state, OnlyState: true})
	return nil
}

// report sends an install result, or keeps the latest per server until the
// panel is back (it would otherwise show the install as running forever).
func (l *Link) report(r nodeapi.InstallResult) {
	if l.notify(nodeapi.NotifyInstallResult, r) {
		return
	}
	l.mu.Lock()
	if old, ok := l.pending[r.ID]; ok && r.OnlyState && !old.OnlyState {
		old.State = r.State
		r = old
	}
	l.pending[r.ID] = r
	l.mu.Unlock()
}

func (l *Link) flushPending() {
	l.mu.Lock()
	list := l.pending
	l.pending = map[string]nodeapi.InstallResult{}
	l.mu.Unlock()
	for _, r := range list {
		l.report(r)
	}
}

// ---- calls from the panel ----

func decode[T any](data json.RawMessage) (T, error) {
	var v T
	err := json.Unmarshal(data, &v)
	return v, err
}

func (l *Link) remember(s *serverrt.Server) {
	if s == nil {
		return
	}
	l.mu.Lock()
	l.specs[s.ID] = s
	l.mu.Unlock()
}

// runtimeErr gives the panel a code for the errors it maps back.
func runtimeErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, serverrt.ErrRunning):
		return &protocol.RemoteError{Code: nodeapi.CodeRunning, Message: err.Error()}
	case errors.Is(err, serverrt.ErrNotRunning):
		return &protocol.RemoteError{Code: nodeapi.CodeNotRunning, Message: err.Error()}
	case errors.Is(err, serverrt.ErrBusy):
		return &protocol.RemoteError{Code: nodeapi.CodeBusy, Message: err.Error()}
	case errors.Is(err, serverrt.ErrProbeUnsupported):
		return &protocol.RemoteError{Code: nodeapi.CodeProbeUnsupported, Message: err.Error()}
	case errors.Is(err, serverrt.ErrProbeBusy):
		return &protocol.RemoteError{Code: nodeapi.CodeProbeBusy, Message: err.Error()}
	case errors.Is(err, serverrt.ErrNoAnswer):
		return &protocol.RemoteError{Code: nodeapi.CodeNoAnswer, Message: err.Error()}
	}
	return err
}

func (l *Link) handlers(p *protocol.Peer) {
	p.Handle(nodeapi.CallRestore, func(ctx context.Context, data json.RawMessage) (any, error) {
		in, err := decode[nodeapi.Restore](data)
		if err != nil {
			return nil, err
		}
		l.rt.SetBehindProxy(in.BehindProxy)
		// the first restore reconnects servers that kept running while the agent
		// was away; later ones (the panel reconnected) only add servers this
		// agent does not track yet
		l.mu.Lock()
		first := !l.restored
		l.restored = true
		var fresh []*serverrt.Server
		for _, s := range in.Servers {
			if _, known := l.specs[s.ID]; first || !known {
				fresh = append(fresh, s)
			}
			l.specs[s.ID] = s
		}
		l.mu.Unlock()
		l.rt.Restore(fresh)
		if first {
			go l.rt.Autostart(context.WithoutCancel(ctx), fresh)
		}
		out := map[string]nodeapi.Restored{}
		for _, s := range in.Servers {
			snap, _, cancel := l.rt.Subscribe(s.ID)
			cancel()
			_, at := l.rt.Status(s.ID)
			r := nodeapi.Restored{Snapshot: snap, CanCommand: l.rt.CanCommand(s.ID), ProxyProtocol: l.rt.ProxyProtocol(s.ID)}
			if !at.IsZero() {
				r.StartedAt = at.Unix()
			}
			out[s.ID] = r
		}
		go l.flushPending()
		return out, nil
	})
	p.Handle(nodeapi.CallInstall, func(ctx context.Context, data json.RawMessage) (any, error) {
		in, err := decode[nodeapi.Install](data)
		if err != nil || in.Server == nil {
			return nil, errors.New("bad install call")
		}
		l.mu.Lock()
		if in.APIURL != "" {
			l.apiURL = in.APIURL
		}
		l.mu.Unlock()
		l.remember(in.Server)
		l.rt.Install(in.Server, in.AcceptEULA)
		return nil, nil
	})
	server := func(f func(*serverrt.Server) error) protocol.Handler {
		return func(ctx context.Context, data json.RawMessage) (any, error) {
			in, err := decode[nodeapi.ServerParams](data)
			if err != nil || in.Server == nil {
				return nil, errors.New("bad call")
			}
			l.remember(in.Server)
			return nil, runtimeErr(f(in.Server))
		}
	}
	byID := func(f func(string) error) protocol.Handler {
		return func(ctx context.Context, data json.RawMessage) (any, error) {
			in, err := decode[nodeapi.IDParams](data)
			if err != nil || in.ID == "" {
				return nil, errors.New("bad call")
			}
			return nil, runtimeErr(f(in.ID))
		}
	}
	p.Handle(nodeapi.CallStart, server(l.rt.Start))
	p.Handle(nodeapi.CallRestart, server(l.rt.Restart))
	p.Handle(nodeapi.CallStop, byID(l.rt.Stop))
	p.Handle(nodeapi.CallKill, byID(l.rt.Kill))
	p.Handle(nodeapi.CallDelete, func(ctx context.Context, data json.RawMessage) (any, error) {
		in, err := decode[nodeapi.IDParams](data)
		if err != nil || in.ID == "" {
			return nil, errors.New("bad call")
		}
		if err := l.rt.Delete(ctx, in.ID); err != nil {
			return nil, runtimeErr(err)
		}
		l.mu.Lock()
		delete(l.specs, in.ID)
		delete(l.pending, in.ID)
		l.mu.Unlock()
		return nil, nil
	})
	p.Handle(nodeapi.CallCommand, func(ctx context.Context, data json.RawMessage) (any, error) {
		in, err := decode[nodeapi.Command](data)
		if err != nil || in.ID == "" {
			return nil, errors.New("bad call")
		}
		return nil, runtimeErr(l.rt.CommandEcho(in.ID, in.Line, in.Echo))
	})
	p.Handle(nodeapi.CallProbe, func(ctx context.Context, data json.RawMessage) (any, error) {
		in, err := decode[nodeapi.Probe](data)
		if err != nil || in.ID == "" {
			return nil, errors.New("bad call")
		}
		st, err := l.rt.Probe(ctx, in.ID, in.Kind)
		if err != nil {
			return nil, runtimeErr(err)
		}
		return st, nil
	})
	p.Handle(nodeapi.CallNote, func(ctx context.Context, data json.RawMessage) (any, error) {
		in, err := decode[nodeapi.Note](data)
		if err != nil || in.ID == "" {
			return nil, errors.New("bad call")
		}
		l.rt.Note(in.ID, "%s", in.Text)
		return nil, nil
	})
	p.Handle(nodeapi.CallStream, func(ctx context.Context, data json.RawMessage) (any, error) {
		in, err := decode[nodeapi.StreamOpen](data)
		if err != nil || in.Token == "" {
			return nil, errors.New("bad stream call")
		}
		switch in.Kind {
		case nodeapi.StreamGame:
			return nil, l.gameStream(ctx, in)
		case nodeapi.StreamUpload:
			return l.uploadStream(ctx, in)
		case nodeapi.StreamDownload:
			return nil, l.downloadStream(ctx, in)
		case nodeapi.StreamBackupDownload:
			return nil, l.backupStream(ctx, in)
		case nodeapi.StreamBackupStore:
			return nil, l.backupStoreStream(ctx, in)
		case nodeapi.StreamSFTP:
			return nil, l.sftpStream(ctx, in)
		case nodeapi.StreamBackupRead, nodeapi.StreamBackupZip:
			return nil, l.browseHost().Stream(ctx, in)
		}
		return nil, fmt.Errorf("unknown stream kind %q (update the agent)", in.Kind)
	})
	l.backupHandlers(p)
	nodeapi.HandleBackupBrowse(p, l.browseHost())
	nodeapi.HandleDatabases(p, l.db, l.known)
	p.Handle(nodeapi.CallUpdate, func(ctx context.Context, data json.RawMessage) (any, error) {
		in, err := decode[nodeapi.AgentUpdate](data)
		if err != nil {
			return nil, errors.New("bad call")
		}
		if l.OnUpdate == nil {
			return nil, errors.New("this agent cannot update itself")
		}
		return l.OnUpdate(ctx, in)
	})
	p.Handle(nodeapi.CallFiles, func(ctx context.Context, data json.RawMessage) (any, error) {
		in, err := decode[nodeapi.FilesOp](data)
		if err != nil || in.Server == "" {
			return nil, errors.New("bad call")
		}
		root, err := l.root(in.Server)
		if err != nil {
			return nil, err
		}
		defer root.Close()
		// the context stops a plugin download when the panel gives up
		if in.ProgressID != "" {
			ctx = progress.With(ctx, nodeapi.ProgressReporter(l.notify, in.Server, nodeapi.CallFiles, in.ProgressID))
		}
		res, err := fileops.DoContext(ctx, root, in.Op, in.Params)
		return res, fileErr(err)
	})
}

// sftpStream serves one SFTP session in a server's folder. The panel keeps
// SSH and the login; the node only sees the SFTP subsystem's bytes.
func (l *Link) sftpStream(ctx context.Context, in nodeapi.StreamOpen) error {
	root, err := l.root(in.Server)
	if err != nil {
		return err
	}
	defer root.Close()
	c, err := l.openStream(ctx, in.Token)
	if err != nil {
		return err
	}
	defer c.Close()
	return sftpd.Serve(c, root, sftpd.Options{
		NoRead: in.Paths,
		CanWrite: func() error {
			if why := l.rt.Held(in.Server); why != "" {
				return errors.New(why)
			}
			if st, _ := l.rt.Status(in.Server); st == serverrt.StateInstalling {
				return errors.New("the server is installing")
			}
			return nil
		},
	})
}

// root opens a server's folder, for file operations.
func (l *Link) root(id string) (*os.Root, error) {
	l.mu.Lock()
	_, known := l.specs[id]
	l.mu.Unlock()
	if !known {
		return nil, &protocol.RemoteError{Code: fileops.CodeNotFound, Message: "This node does not know that server."}
	}
	r, err := os.OpenRoot(l.rt.Dir(id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, &protocol.RemoteError{Code: fileops.CodeConflict, Message: "The server has no files yet. Install it first."}
	}
	return r, err
}

// fileErr carries a fileops error code to the panel.
func fileErr(err error) error {
	var fe *fileops.Error
	if errors.As(err, &fe) {
		return &protocol.RemoteError{Code: fe.Code, Message: fe.Message}
	}
	return err
}

// openStream dials the panel's stream endpoint for a stream.open call.
func (l *Link) openStream(ctx context.Context, token string) (net.Conn, error) {
	ws, err := l.dial(context.WithoutCancel(ctx), l.wsURL(nodeapi.StreamPath)+"?token="+url.QueryEscape(token))
	if err != nil {
		return nil, err
	}
	ws.SetReadLimit(maxFrame)
	return websocket.NetConn(context.Background(), ws, websocket.MessageBinary), nil
}

// uploadStream stores what the panel sends; the reply carries the size.
func (l *Link) uploadStream(ctx context.Context, in nodeapi.StreamOpen) (any, error) {
	root, err := l.root(in.Server)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	c, err := l.openStream(ctx, in.Token)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	n, err := fileops.Upload(root, in.Path, c)
	if err != nil {
		return nil, fileErr(err)
	}
	return nodeapi.UploadResult{Size: n}, nil
}

// downloadStream sends a file or a zip and closes the stream.
func (l *Link) downloadStream(ctx context.Context, in nodeapi.StreamOpen) error {
	root, err := l.root(in.Server)
	if err != nil {
		return err
	}
	defer root.Close()
	c, err := l.openStream(ctx, in.Token)
	if err != nil {
		return err
	}
	err = fileops.WriteDownload(root, in.Paths, c)
	c.Close()
	return fileErr(err)
}

// gameStream connects the server's game port to a new stream to the panel.
func (l *Link) gameStream(ctx context.Context, in nodeapi.StreamOpen) error {
	l.mu.Lock()
	s := l.specs[in.Server]
	l.mu.Unlock()
	if s == nil {
		return errors.New("unknown server")
	}
	var d net.Dialer
	dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	backend, err := d.DialContext(dctx, "tcp", l.rt.BackendAddr(s))
	cancel()
	if err != nil {
		return fmt.Errorf("the server is not reachable on the node: %w", err)
	}
	panel, err := l.openStream(ctx, in.Token)
	if err != nil {
		backend.Close()
		return err
	}
	go pipe(panel, backend)
	return nil
}

// pipe copies both ways and closes both ends when either side is done.
func pipe(a, b net.Conn) {
	done := make(chan struct{}, 2)
	cp := func(dst, src net.Conn) {
		buf := make([]byte, 32<<10)
		for {
			n, err := src.Read(buf)
			if n > 0 {
				if _, werr := dst.Write(buf[:n]); werr != nil {
					break
				}
			}
			if err != nil {
				break
			}
		}
		done <- struct{}{}
	}
	go cp(a, b)
	go cp(b, a)
	<-done
	a.Close()
	b.Close()
	<-done
}

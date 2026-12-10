package link

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Craterium/Craterium/pkg/backupfs"
	"github.com/Craterium/Craterium/pkg/nodeapi"
	"github.com/Craterium/Craterium/pkg/protocol"
	"github.com/Craterium/Craterium/pkg/serverrt"
)

// fakePanel answers the agent's stream connections: each one-time token
// sends its bytes and closes, like the panel does for backup.store.
type fakePanel struct {
	mu     sync.Mutex
	bodies map[string][]byte
	opened atomic.Int32
}

func (p *fakePanel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer node-token" {
		http.Error(w, "unknown agent token", http.StatusUnauthorized)
		return
	}
	p.mu.Lock()
	body, ok := p.bodies[r.URL.Query().Get("token")]
	p.mu.Unlock()
	if !ok {
		http.Error(w, "unknown stream", http.StatusNotFound)
		return
	}
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{protocol.SubProtocol}})
	if err != nil {
		return
	}
	p.opened.Add(1)
	c := websocket.NetConn(context.Background(), ws, websocket.MessageBinary)
	c.Write(body)
	c.Close()
}

func TestBackupStoreStream(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	panel := &fakePanel{bodies: map[string][]byte{}}
	mux := http.NewServeMux()
	mux.Handle(nodeapi.StreamPath, panel)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	data := t.TempDir()
	l, err := New(ts.URL, "node-token", "test", data, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	l.disk = backupfs.Disk{Root: filepath.Join(data, "backups"), ServerDir: func(id string) string { return filepath.Join(data, "servers", id) }}
	l.specs["s1"] = &serverrt.Server{ID: "s1"}

	archive := []byte(strings.Repeat("archive bytes ", 1000))
	sum := sha256.Sum256(archive)
	sha := hex.EncodeToString(sum[:])
	open := func(token, file string, size int64, sha string, body []byte) error {
		panel.mu.Lock()
		panel.bodies[token] = body
		panel.mu.Unlock()
		return l.backupStoreStream(ctx, nodeapi.StreamOpen{Token: token, Kind: nodeapi.StreamBackupStore, Server: "s1", Path: file, Size: size, SHA256: sha})
	}

	// the whole archive with the right checksum is kept
	if err := open("t1", "up.tar.zst", int64(len(archive)), sha, archive); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(data, "backups", "s1", "up.tar.zst")); string(got) != string(archive) {
		t.Fatal("stored archive differs")
	}

	// a damaged or cut-off archive is not kept, and no .partial is left
	if err := open("t2", "bad.tar.zst", int64(len(archive)), strings.Repeat("0", 64), archive); err == nil {
		t.Fatal("damaged archive accepted")
	}
	if err := open("t3", "cut.tar.zst", int64(len(archive)), sha, archive[:100]); err == nil {
		t.Fatal("cut-off archive accepted")
	}
	left, _ := filepath.Glob(filepath.Join(data, "backups", "s1", "*"))
	if len(left) != 1 {
		t.Fatalf("files left: %v", left)
	}

	// refused before the stream opens: unknown server, no checksum, no room
	before := panel.opened.Load()
	if err := l.backupStoreStream(ctx, nodeapi.StreamOpen{Token: "t4", Kind: nodeapi.StreamBackupStore, Server: "other", Path: "x.tar.zst", Size: 1, SHA256: sha}); err == nil {
		t.Fatal("unknown server accepted")
	}
	if err := open("t5", "x.tar.zst", 1, "", archive); err == nil {
		t.Fatal("missing checksum accepted")
	}
	if err := open("t6", "huge.tar.zst", 1<<60, sha, archive); err == nil || !strings.Contains(err.Error(), "space") {
		t.Fatalf("no room: %v", err)
	}
	if panel.opened.Load() != before {
		t.Fatal("a refused store opened its stream")
	}
}

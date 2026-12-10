package link

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"

	"github.com/Craterium/Craterium/pkg/backupfs"
	"github.com/Craterium/Craterium/pkg/nodeapi"
	"github.com/Craterium/Craterium/pkg/progress"
	"github.com/Craterium/Craterium/pkg/protocol"
	"github.com/Craterium/Craterium/pkg/serverrt"
)

// Backups of this node's servers are stored here, in <data_dir>/backups. The
// panel decides when to take, upload, restore and delete them (it keeps the
// records, pauses saving and applies retention); the agent only does the file
// work, with the same code as the panel's local node (pkg/backupfs). S3
// settings come with each call and are never written to disk here.

// RecoverBackups removes partial archives and rolls back a restore that was
// interrupted in the middle of swapping a server's folder. Call it before Run,
// so it happens before any server is started.
func (l *Link) RecoverBackups(log *slog.Logger) { l.disk.Recover(log) }

// backupErr carries ErrMissing to the panel as a code it maps back.
func backupErr(err error) error {
	if errors.Is(err, backupfs.ErrMissing) {
		return &protocol.RemoteError{Code: nodeapi.CodeBackupMissing, Message: err.Error()}
	}
	return err
}

// known refuses servers this agent was never told about.
func (l *Link) known(id string) error {
	l.mu.Lock()
	_, ok := l.specs[id]
	l.mu.Unlock()
	if !ok {
		return errors.New("this node does not know that server")
	}
	return nil
}

func (l *Link) backupHandlers(p *protocol.Peer) {
	// every archive on this node, so the panel can find ones it has no record of
	p.Handle(nodeapi.CallBackupList, func(ctx context.Context, _ json.RawMessage) (any, error) {
		files, err := l.disk.BackupList(ctx)
		if err != nil {
			return nil, err
		}
		return nodeapi.BackupList{Files: files}, nil
	})
	p.Handle(nodeapi.CallBackupArchive, func(ctx context.Context, data json.RawMessage) (any, error) {
		in, err := decode[nodeapi.BackupArchive](data)
		if err != nil || in.Server == "" {
			return nil, errors.New("bad call")
		}
		if err := l.known(in.Server); err != nil {
			return nil, err
		}
		return l.disk.BackupArchive(l.reporting(ctx, in.Server, nodeapi.CallBackupArchive), in.Server, in.ArchiveRequest)
	})
	p.Handle(nodeapi.CallBackupUpload, func(ctx context.Context, data json.RawMessage) (any, error) {
		in, err := decode[nodeapi.BackupUpload](data)
		if err != nil || in.Server == "" {
			return nil, errors.New("bad call")
		}
		return nil, backupErr(l.disk.BackupUpload(l.reporting(ctx, in.Server, nodeapi.CallBackupUpload), in.Server, in.File, in.Target))
	})
	// works for servers this agent no longer knows: the panel deletes the
	// backups of a server right after the server itself
	p.Handle(nodeapi.CallBackupRemove, func(ctx context.Context, data json.RawMessage) (any, error) {
		in, err := decode[nodeapi.BackupRemove](data)
		if err != nil || in.Server == "" {
			return nil, errors.New("bad call")
		}
		return nil, l.disk.BackupRemove(ctx, in.Server, in.File)
	})
	p.Handle(nodeapi.CallBackupReplace, func(ctx context.Context, data json.RawMessage) (any, error) {
		in, err := decode[nodeapi.BackupReplace](data)
		if err != nil || in.Server == "" {
			return nil, errors.New("bad call")
		}
		if err := l.known(in.Server); err != nil {
			return nil, err
		}
		// the panel holds the server on its side; holding it here as well keeps
		// anything on the node (the autostart after an agent restart) from
		// starting it while its folder is swapped
		release, err := l.rt.Hold(in.Server, "a backup is being restored")
		if err != nil {
			return nil, runtimeErr(err)
		}
		defer release()
		if !l.rt.Stopped(in.Server) {
			return nil, runtimeErr(serverrt.ErrRunning)
		}
		w, err := l.disk.BackupReplace(l.reporting(ctx, in.Server, nodeapi.CallBackupReplace), in.Server, in.Source)
		if err != nil {
			return nil, backupErr(err)
		}
		return nodeapi.BackupReplaced{Warnings: w}, nil
	})
}

// reporting sends the progress of a call on a server to the panel (as
// nodeapi.NotifyProgress, at most every 250 ms). Panels before it ignore it.
func (l *Link) reporting(ctx context.Context, server, call string) context.Context {
	return progress.With(ctx, nodeapi.ProgressReporter(l.notify, server, call, ""))
}

// backupStoreStream receives a backup archive the panel converted (an
// uploaded backup) and stores it in this node's backups folder. A full disk
// is refused before the stream opens; the file is kept only when its size and
// SHA-256 match what the panel announced.
func (l *Link) backupStoreStream(ctx context.Context, in nodeapi.StreamOpen) error {
	if err := l.known(in.Server); err != nil {
		return err
	}
	if in.Size < 0 || len(in.SHA256) != 64 {
		return errors.New("bad backup.store stream: size and sha256 are required")
	}
	if err := l.disk.ReceiveSpace(in.Size); err != nil {
		return err
	}
	c, err := l.openStream(ctx, in.Token)
	if err != nil {
		return err
	}
	defer c.Close()
	return l.disk.BackupReceive(ctx, in.Server, in.Path, c, in.Size, in.SHA256)
}

// backupStream sends a backup archive to the panel. A missing file fails the
// call before the stream opens, so the panel can fall back to S3.
func (l *Link) backupStream(ctx context.Context, in nodeapi.StreamOpen) error {
	f, _, err := l.disk.BackupOpen(ctx, in.Server, in.Path)
	if err != nil {
		return backupErr(err)
	}
	defer f.Close()
	c, err := l.openStream(ctx, in.Token)
	if err != nil {
		return err
	}
	_, err = io.Copy(c, f)
	if cerr := c.Close(); err == nil {
		err = cerr
	}
	return err
}

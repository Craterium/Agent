package link

import (
	"context"
	"net"

	"github.com/Craterium/Craterium/pkg/nodeapi"
	"github.com/Craterium/Craterium/pkg/serverrt"
)

// browseHost lets the panel browse this node's backups and restore single
// files and folders from them (nodeapi.FeatureBackupBrowse; the calls and
// streams are answered by nodeapi.HandleBackupBrowse and BrowseHost.Stream
// with pkg/backupfs). The panel checks who may and the server's state.
func (l *Link) browseHost() nodeapi.BrowseHost {
	return nodeapi.BrowseHost{
		Disk:  l.disk,
		Known: l.known,
		// a world restored in place: like backup.replace, nothing on the
		// node (its autostart) may start the server meanwhile
		HoldStopped: func(id string) (func(), error) {
			release, err := l.rt.Hold(id, "files are being restored from a backup")
			if err != nil {
				return nil, runtimeErr(err)
			}
			if !l.rt.Stopped(id) {
				release()
				return nil, runtimeErr(serverrt.ErrRunning)
			}
			return release, nil
		},
		Notify:     l.notify,
		OpenStream: func(ctx context.Context, token string) (net.Conn, error) { return l.openStream(ctx, token) },
	}
}

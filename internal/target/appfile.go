package target

import "context"

// AppFiler is implemented by targets that can write and read a file in an
// installed app's data container. Only a physical iPhone does: a simulator's
// container is a folder on this Mac, and Android has adb.
type AppFiler interface {
	// CheckAppFile is the app name and path check alone, with no I/O. It
	// wraps ErrBadLaunchName or ErrBadAppPath.
	CheckAppFile(app, rel string) error

	// PutAppFile copies the local file src into app's container at rel,
	// replacing what is there.
	PutAppFile(ctx context.Context, app, rel, src string) error

	// GetAppFile copies rel out of app's container to the local file dst.
	// A file that is not there wraps fs.ErrNotExist, and an app that is not
	// installed ErrAppNotInstalled.
	GetAppFile(ctx context.Context, app, rel, dst string) error
}

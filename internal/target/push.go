package target

import "context"

// A Pusher delivers a simulated remote notification to an app. Only an iOS
// simulator does.
type Pusher interface {
	// Push hands payload, an APNs JSON object, to the app with this bundle
	// ID. It is ErrAppNotInstalled when the target has no such app.
	Push(ctx context.Context, bundle string, payload []byte) error
}

package pusher

import "github.com/laravel/reverb-go/internal/apps"

// NodePublisher is implemented by the scaling driver (Redis) to fan an event
// out across the cluster. The HTTP API publishes both locally (immediate
// delivery to subscribers on this node) and through the publisher (delivery
// to subscribers on every other node).
type NodePublisher interface {
	Publish(app *apps.Application, ev EventPayload) error
	PublishTerminate(app *apps.Application, userID string) error
}

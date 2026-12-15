package target

// Groups a device is offered under. An AVD that is a TV, watch, car or
// desktop has none and is left out; apksim offers a TV and a watch profile.
const (
	GroupPhone    = "phone"
	GroupFoldable = "foldable"
	GroupTablet   = "tablet"
	GroupTV       = "tv"
	GroupWear     = "wear"
)

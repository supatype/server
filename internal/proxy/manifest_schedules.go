package proxy

import schedspec "github.com/supatype/server/internal/schedules/spec"

// mergeSchedules takes the overlay's schedules wholesale: a job removed from the project has to stop
// at once, and a per-key merge would keep running it. An overlay that says nothing (nil) leaves the
// base alone; an empty one clears it.
func mergeSchedules(base, overlay *RouteManifest) {
	if overlay.Schedules != nil {
		base.Schedules = schedspec.CloneSchedules(overlay.Schedules)
	}
}

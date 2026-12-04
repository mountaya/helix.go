package temporal

import (
	"strings"
	"unicode"

	"github.com/mountaya/helix.go/errorstack"

	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

// ConfigVersioning configures Worker Versioning for a worker: the Worker Deployment
// it belongs to, and the version of that deployment, its Build ID, that the worker
// runs.
//
// A versioned worker is sent the tasks of its own version alone. The server starts
// new workflows on the version that is the deployment's current one, and a workflow
// stays on the version it started on or moves on as its versioning behavior says. A
// Pinned workflow finishes on the version it started on, so a change to its code
// never needs a patch. An AutoUpgrade workflow moves to each new current version, so
// a change to its code needs workflow.GetVersion. Each workflow declares its behavior
// when it is registered, with WithVersioningBehavior, unless DefaultBehavior gives one
// to all of them.
//
// The worker does not make its version current: Temporal's CLI or API does, or on
// Kubernetes Temporal's Worker Controller, which also hands the deployment name and
// the Build ID to the pods it runs, as TEMPORAL_DEPLOYMENT_NAME and
// TEMPORAL_WORKER_BUILD_ID. Until a version is current, new workflows go to
// unversioned workers. A version must also go on running while a Pinned workflow is
// open on it, which a rolling update replacing its workers in place does not allow:
// deploy each version beside the previous one, and retire that one once it has
// drained.
//
// Work a service must do once per version, such as bringing its schedules in line
// with the code, goes in Worker.OnCurrent, which runs it once the version is current.
type ConfigVersioning struct {

	// Enabled opts the worker into Worker Versioning. When disabled, the worker is
	// unversioned, and the other fields are ignored.
	//
	// Default:
	//
	//   false
	Enabled bool `json:"enabled"`

	// DeploymentName names the Worker Deployment the worker belongs to: the service,
	// all of whose workers use the same name whatever task queue each serves, so that
	// a workflow and the activities it schedules on another task queue are routed to
	// the same version.
	//
	// Required when Enabled.
	DeploymentName string `json:"deployment_name"`

	// BuildID identifies the version of the deployment the worker runs: every worker
	// running the same code has the same one, and a change to the code needs a new
	// one. An image tag or a commit that names the code exactly is a good Build ID.
	//
	// Required when Enabled.
	BuildID string `json:"build_id"`

	// DefaultBehavior is the versioning behavior of a workflow registered without
	// WithVersioningBehavior. Left unspecified, as Temporal recommends, every
	// workflow declares its own, and registering one that does not panics, as the
	// SDK does. In JSON, 1 is workflow.VersioningBehaviorPinned and 2 is
	// workflow.VersioningBehaviorAutoUpgrade.
	//
	// Default:
	//
	//   workflow.VersioningBehaviorUnspecified
	DefaultBehavior workflow.VersioningBehavior `json:"default_behavior,omitzero"`
}

// validate returns the entries describing what is not valid in cfg, at paths
// rooted at "config", "versioning". Nothing is checked when versioning is not
// enabled, since nothing else is used then.
func (cfg *ConfigVersioning) validate() []errorstack.Entry {
	if !cfg.Enabled {
		return nil
	}

	var entries []errorstack.Entry
	for _, field := range []struct {
		value string
		path  string
	}{
		{value: cfg.DeploymentName, path: "deployment_name"},
		{value: cfg.BuildID, path: "build_id"},
	} {
		switch {
		case field.value == "":
			entries = append(entries, errorstack.Entry{
				Message: "Must be set",
				Path:    []any{"config", "versioning", field.path},
			})
		case strings.ContainsFunc(field.value, unicode.IsSpace):
			entries = append(entries, errorstack.Entry{
				Message: "Must not contain whitespace",
				Path:    []any{"config", "versioning", field.path},
			})
		}
	}

	switch cfg.DefaultBehavior {
	case workflow.VersioningBehaviorUnspecified, workflow.VersioningBehaviorPinned, workflow.VersioningBehaviorAutoUpgrade:
	default:
		entries = append(entries, errorstack.Entry{
			Message: "Must be unspecified (0), pinned (1) or auto-upgrade (2)",
			Path:    []any{"config", "versioning", "default_behavior"},
		})
	}

	return entries
}

// version returns the deployment version a worker cfg configures runs, or nil for
// an unversioned one.
func (cfg *ConfigVersioning) version() *worker.WorkerDeploymentVersion {
	if !cfg.Enabled {
		return nil
	}

	return &worker.WorkerDeploymentVersion{
		DeploymentName: cfg.DeploymentName,
		BuildID:        cfg.BuildID,
	}
}

// deploymentOptions returns the SDK's deployment options of a worker cfg
// configures: none for an unversioned one. Leaving them all unset is also what
// keeps DefaultBehavior from the SDK when versioning is disabled, since the SDK
// panics on a default behavior without versioning.
func (cfg *ConfigVersioning) deploymentOptions() worker.DeploymentOptions {
	version := cfg.version()
	if version == nil {
		return worker.DeploymentOptions{}
	}

	return worker.DeploymentOptions{
		UseVersioning:             true,
		Version:                   *version,
		DefaultVersioningBehavior: cfg.DefaultBehavior,
	}
}

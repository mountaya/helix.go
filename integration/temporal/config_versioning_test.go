package temporal

import (
	"testing"

	"github.com/mountaya/helix.go/errorstack"

	"github.com/stretchr/testify/assert"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

func TestConfigVersioning_Validate(t *testing.T) {
	testcases := []struct {
		name    string
		cfg     ConfigVersioning
		entries []errorstack.Entry
	}{
		{
			name: "disabled versioning checks nothing it holds",
			cfg: ConfigVersioning{
				DeploymentName:  "orders service",
				DefaultBehavior: workflow.VersioningBehavior(9),
			},
		},
		{
			name: "enabled versioning with a name, a build ID and no default is valid",
			cfg:  ConfigVersioning{Enabled: true, DeploymentName: "orders", BuildID: "v1"},
		},
		{
			name: "both behaviors are valid defaults",
			cfg: ConfigVersioning{
				Enabled:         true,
				DeploymentName:  "orders",
				BuildID:         "v1",
				DefaultBehavior: workflow.VersioningBehaviorAutoUpgrade,
			},
		},
		{
			name: "enabled versioning needs a name and a build ID",
			cfg:  ConfigVersioning{Enabled: true},
			entries: []errorstack.Entry{
				{Message: "Must be set", Path: []any{"config", "versioning", "deployment_name"}},
				{Message: "Must be set", Path: []any{"config", "versioning", "build_id"}},
			},
		},
		{
			name: "whitespace in the name or the build ID and an unknown behavior are refused",
			cfg: ConfigVersioning{
				Enabled:         true,
				DeploymentName:  "orders service",
				BuildID:         "v1\n",
				DefaultBehavior: workflow.VersioningBehavior(3),
			},
			entries: []errorstack.Entry{
				{Message: "Must not contain whitespace", Path: []any{"config", "versioning", "deployment_name"}},
				{Message: "Must not contain whitespace", Path: []any{"config", "versioning", "build_id"}},
				{Message: "Must be unspecified (0), pinned (1) or auto-upgrade (2)", Path: []any{"config", "versioning", "default_behavior"}},
			},
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.entries, tc.cfg.validate())
		})
	}
}

// An unversioned worker hands the SDK no deployment option at all, a default
// behavior included: the SDK panics on one without versioning.
func TestConfigVersioning_DeploymentOptions(t *testing.T) {
	disabled := ConfigVersioning{
		DeploymentName:  "orders",
		BuildID:         "v1",
		DefaultBehavior: workflow.VersioningBehaviorPinned,
	}
	assert.Nil(t, disabled.version())
	assert.Zero(t, disabled.deploymentOptions())

	enabled := disabled
	enabled.Enabled = true
	assert.Equal(t, &worker.WorkerDeploymentVersion{DeploymentName: "orders", BuildID: "v1"}, enabled.version())
	assert.Equal(t, worker.DeploymentOptions{
		UseVersioning:             true,
		Version:                   worker.WorkerDeploymentVersion{DeploymentName: "orders", BuildID: "v1"},
		DefaultVersioningBehavior: workflow.VersioningBehaviorPinned,
	}, enabled.deploymentOptions())
}

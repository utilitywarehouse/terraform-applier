package runner

import (
	"slices"
	"strings"
	"testing"
)

func TestInitArgs(t *testing.T) {
	baseArgs := []string{"init", "-no-color", "-input=false", "-backend=true", "-get=true", "-upgrade=false"}

	tests := []struct {
		name             string
		lockFileReadOnly bool
		want             []string
	}{
		{
			name:             "enforces read-only lock file",
			lockFileReadOnly: true,
			want: append(
				slices.Clone(baseArgs),
				"-backend-config=bucket=state",
				"-lockfile=readonly",
			),
		},
		{
			name:             "allows lock file updates",
			lockFileReadOnly: false,
			want: append(
				slices.Clone(baseArgs),
				"-backend-config=bucket=state",
			),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			te := &tfRunner{lockFileReadOnly: tt.lockFileReadOnly}
			if got := te.initArgs(map[string]string{"bucket": "state"}); !slices.Equal(got, tt.want) {
				t.Fatalf("initArgs() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestTerraformEnv(t *testing.T) {
	t.Setenv("CHECKPOINT_DISABLE", "1")

	env := map[string]string{}
	for _, kv := range terraformEnv(map[string]string{
		"HOME":         "/module",
		"TF_LOG":       "TRACE",
		"TF_WORKSPACE": "default",
	}) {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			t.Fatalf("invalid env entry %q", kv)
		}
		env[k] = v
	}

	if env["HOME"] != "/module" {
		t.Fatalf("HOME = %q, want /module", env["HOME"])
	}
	if env["TF_IN_AUTOMATION"] != "1" {
		t.Fatalf("TF_IN_AUTOMATION = %q, want 1", env["TF_IN_AUTOMATION"])
	}
	if env["CHECKPOINT_DISABLE"] != "1" {
		t.Fatalf("CHECKPOINT_DISABLE = %q, want 1", env["CHECKPOINT_DISABLE"])
	}
	if env["TF_LOG"] != "" {
		t.Fatalf("TF_LOG = %q, want empty", env["TF_LOG"])
	}
	if _, ok := env["TF_WORKSPACE"]; ok {
		t.Fatal("TF_WORKSPACE should be removed")
	}
}

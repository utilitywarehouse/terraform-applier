package v1beta1_test

import (
	"testing"
	"time"

	"github.com/utilitywarehouse/terraform-applier/api/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestRequest_IsApply(t *testing.T) {
	tests := []struct {
		name          string
		requestType   string
		specPlanOnly  *bool
		specAutoApply *bool
		expected      bool
	}{
		{
			name:          "Global Lock: ForcedApply should be downgraded to Plan",
			requestType:   v1beta1.ForcedApply,
			specPlanOnly:  new(true),
			specAutoApply: new(true),
			expected:      false,
		}, {
			name:          "Global Lock: ScheduledRun should stay Plan",
			requestType:   v1beta1.ScheduledRun,
			specPlanOnly:  new(true),
			specAutoApply: new(true),
			expected:      false,
		}, {
			name:          "Auto-Apply Enabled: ScheduledRun should Apply (return false)",
			requestType:   v1beta1.ScheduledRun,
			specPlanOnly:  new(false),
			specAutoApply: new(true),
			expected:      true,
		}, {
			name:          "Auto-Apply Disabled: ScheduledRun should Plan",
			requestType:   v1beta1.ScheduledRun,
			specPlanOnly:  new(false),
			specAutoApply: new(false),
			expected:      false,
		}, {
			name:          "Auto-Apply Enabled: PollingRun should Apply (return false)",
			requestType:   v1beta1.PollingRun,
			specPlanOnly:  new(false),
			specAutoApply: new(true),
			expected:      true,
		}, {
			name:          "ForcedApply: Should Apply when no global lock exists",
			requestType:   v1beta1.ForcedApply,
			specPlanOnly:  new(false),
			specAutoApply: new(false),
			expected:      true,
		},
		{
			name:          "ForcedPlan: Should always be Plan",
			requestType:   v1beta1.ForcedPlan,
			specPlanOnly:  new(false),
			specAutoApply: new(true),
			expected:      false,
		}, {
			name:          "PR Plan: Should always be Plan regardless of AutoApply",
			requestType:   v1beta1.PRPlan,
			specPlanOnly:  new(false),
			specAutoApply: new(true),
			expected:      false,
		}, {
			name:          "Unknown Type: Should default to Plan",
			requestType:   "UnknownType",
			specPlanOnly:  new(false),
			specAutoApply: new(true),
			expected:      false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			module := &v1beta1.Module{
				Spec: v1beta1.ModuleSpec{
					PlanOnly:  tt.specPlanOnly,
					AutoApply: tt.specAutoApply,
				},
			}
			req := &v1beta1.Request{Type: tt.requestType}

			result := req.IsApply(module)

			if result != tt.expected {
				t.Errorf("IsPlanOnly() for %s: expected %v, got %v", tt.name, tt.expected, result)
			}
		})
	}
}

func TestRequest_Validate(t *testing.T) {
	const validSHA = "0123456789abcdef0123456789abcdef01234567"

	tests := []struct {
		name    string
		request *v1beta1.Request
		wantErr bool
	}{
		{
			name: "PR plan with full SHA",
			request: &v1beta1.Request{
				RequestedAt: &metav1.Time{Time: time.Unix(1, 0)},
				Type:        v1beta1.PRPlan,
				PR:          &v1beta1.PullRequest{HeadSHA: validSHA},
			},
		},
		{
			name: "PR plan with SHA-256",
			request: &v1beta1.Request{
				RequestedAt: &metav1.Time{Time: time.Unix(1, 0)},
				Type:        v1beta1.PRPlan,
				PR:          &v1beta1.PullRequest{HeadSHA: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},
			},
		},
		{
			name: "PR plan without PR",
			request: &v1beta1.Request{
				RequestedAt: &metav1.Time{Time: time.Unix(1, 0)},
				Type:        v1beta1.PRPlan,
			},
			wantErr: true,
		},
		{
			name: "PR plan with branch name",
			request: &v1beta1.Request{
				RequestedAt: &metav1.Time{Time: time.Unix(1, 0)},
				Type:        v1beta1.PRPlan,
				PR:          &v1beta1.PullRequest{HeadSHA: "pull/123/head"},
			},
			wantErr: true,
		},
		{
			name: "PR plan with abbreviated SHA",
			request: &v1beta1.Request{
				RequestedAt: &metav1.Time{Time: time.Unix(1, 0)},
				Type:        v1beta1.PRPlan,
				PR:          &v1beta1.PullRequest{HeadSHA: "0123456789abcdef"},
			},
			wantErr: true,
		},
		{
			name: "PR plan with malformed SHA",
			request: &v1beta1.Request{
				RequestedAt: &metav1.Time{Time: time.Unix(1, 0)},
				Type:        v1beta1.PRPlan,
				PR:          &v1beta1.PullRequest{HeadSHA: "zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz"},
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.request.Validate(&v1beta1.Module{})
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestRequest_RepoRef(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"
	module := &v1beta1.Module{Spec: v1beta1.ModuleSpec{RepoRef: "HEAD"}}

	prReq := &v1beta1.Request{
		Type: v1beta1.PRPlan,
		PR:   &v1beta1.PullRequest{HeadSHA: sha},
	}
	if got := prReq.RepoRef(module); got != sha {
		t.Errorf("RepoRef() for PRPlan = %q, want %q", got, sha)
	}

	defaultReq := &v1beta1.Request{Type: v1beta1.ScheduledRun}
	if got := defaultReq.RepoRef(module); got != "HEAD" {
		t.Errorf("RepoRef() for ScheduledRun = %q, want HEAD", got)
	}
}

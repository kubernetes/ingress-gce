package utils

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"google.golang.org/api/googleapi"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestIsNetworkMismatchGCEError(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{
			err:  fmt.Errorf("The network tier of external IP is STANDARD, that of Address must be the same."),
			want: true,
		},
		{
			err:  fmt.Errorf("The network tier of external IP is PREMIUM, that of Address must be the same."),
			want: true,
		},
		{
			err:  fmt.Errorf("The network tier of external IP is , that of Address must be the same."),
			want: false,
		},
		{
			err:  fmt.Errorf("The network tier of external IP is"),
			want: false,
		},
		{
			err:  fmt.Errorf("Some dummy string"),
			want: false,
		},
	} {
		if got := IsNetworkTierMismatchGCEError(tc.err); got != tc.want {
			t.Errorf("IsNetworkTierMismatchGCEError(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestIsNetworkMismatchError(t *testing.T) {
	netTierMismatchError := NewNetworkTierErr("forwarding-rule", "premium", "standard")
	for _, tc := range []struct {
		description string
		err         error
		want        bool
	}{
		{
			description: "Good error is wrapped",
			err:         fmt.Errorf("err: %w", netTierMismatchError),
			want:        true,
		},
		{
			description: "Good error is NetworkTierErr type",
			err:         netTierMismatchError,
			want:        true,
		},
		{
			description: "Wrong error is not NetworkTierErr type",
			err:         fmt.Errorf("Wrong error."),
			want:        false,
		},
	} {
		if got := IsNetworkTierError(tc.err); got != tc.want {
			t.Errorf("IsNetworkTierError(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestIsConstraintViolationError(t *testing.T) {
	testCases := []struct {
		desc string
		err  error
		want bool
	}{
		{
			desc: "nil error",
			err:  nil,
			want: false,
		},
		{
			desc: "random error",
			err:  errors.New("random error"),
			want: false,
		},
		{
			desc: "other google api error",
			err: &googleapi.Error{
				Code:    http.StatusBadRequest,
				Message: "invalid arguments",
			},
			want: false,
		},
		{
			desc: "constraint violation google api error",
			err: &googleapi.Error{
				Code:    http.StatusPreconditionFailed,
				Message: "Constraint constraints/compute.restrictLoadBalancerCreationForTypes violated for projects/cf-gcpai-sales-buddy-l-t4. Forwarding Rule projects/cf-gcpai-sales-buddy-l-t4/regions/europe-west4/forwardingRules/k8s2-tcp-mv3ejptg-anthos-identity-servic-gke-oidc-envo-eswdpmuk of type INTERNAL_TCP_UDP is not allowed.",
			},
			want: true,
		},
		{
			desc: "status 412 but not constraint violation",
			err: &googleapi.Error{
				Code:    http.StatusPreconditionFailed,
				Message: "precondition failed for some other reason",
			},
			want: false,
		},
		{
			desc: "constraint violation with custom rule",
			err: &googleapi.Error{
				Code:    http.StatusPreconditionFailed,
				Message: "Operation denied by org policy: [customConstraints/custom.disableLoadBalancersWithLogging] : Some description of why this operation is not allowed.",
			},
			want: true,
		},
	}
	for _, tC := range testCases {
		t.Run(tC.desc, func(t *testing.T) {
			if got := IsConstraintViolationError(tC.err); got != tC.want {
				t.Errorf("IsConstraintViolationError(%v) = %v, want %v", tC.err, got, tC.want)
			}
		})
	}
}

func TestIsInternalForwardingRuleQuotaExceededError(t *testing.T) {
	testCases := []struct {
		desc string
		err  error
		want bool
	}{
		{
			desc: "internal forwarding rule quota exceeded",
			err: &googleapi.Error{
				Code:    http.StatusForbidden,
				Message: "QUOTA_EXCEEDED - Quota 'INTERNAL_FORWARDING_RULES_PER_NETWORK' exceeded.  Limit: 500.0 globally.",
			},
			want: true,
		},
		{
			desc: "different quota exceeded",
			err: &googleapi.Error{
				Code:    http.StatusForbidden,
				Message: "QUOTA_EXCEEDED - Quota 'CPUS' exceeded.  Limit: 24.0 in region us-central1.",
			},
			want: false,
		},
		{
			desc: "permission denied is also 403",
			err: &googleapi.Error{
				Code:    http.StatusForbidden,
				Message: "Required 'compute.forwardingRules.create' permission",
			},
			want: false,
		},
		{
			desc: "quota text without a 403 is not a quota error",
			err:  fmt.Errorf("QUOTA_EXCEEDED - Quota 'INTERNAL_FORWARDING_RULES_PER_NETWORK' exceeded."),
			want: false,
		},
		{desc: "non-googleapi error", err: fmt.Errorf("some other error"), want: false},
		{desc: "nil", err: nil, want: false},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			if got := IsInternalForwardingRuleQuotaExceededError(tc.err); got != tc.want {
				t.Errorf("IsInternalForwardingRuleQuotaExceededError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestIsIPOutOfRangeError(t *testing.T) {
	testCases := []struct {
		desc string
		err  error
		want bool
	}{
		{
			desc: "nil error",
			err:  nil,
			want: false,
		},
		{
			desc: "other googleapi error",
			err:  &googleapi.Error{Code: http.StatusBadRequest, Message: "Some other error"},
			want: false,
		},
		{
			desc: "not a googleapi error",
			err:  fmt.Errorf("Requested internal IP address is outside the network/subnetwork range"),
			want: false,
		},
		{
			desc: "correct googleapi error",
			err:  &googleapi.Error{Code: http.StatusBadRequest, Message: "Invalid value for field 'resource.ipAddress': '10.24.120.53'. Requested internal IP address is outside the network/subnetwork range., invalid"},
			want: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			if got := IsIPOutOfRangeError(tc.err); got != tc.want {
				t.Errorf("IsIPOutOfRangeError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestIsIPSpaceExhaustedError(t *testing.T) {
	testCases := []struct {
		desc string
		err  error
		want bool
	}{
		{
			desc: "ip space exhausted with details",
			err: &googleapi.Error{
				Code:    http.StatusBadRequest,
				Message: "IP_SPACE_EXHAUSTED_WITH_DETAILS - IP space of 'projects/test-project/regions/us-central1/subnetworks/default' is exhausted. Insufficient free IP addresses in the IP range '10.0.0.0/24'.",
			},
			want: true,
		},
		{
			desc: "ip space exhausted",
			err: &googleapi.Error{
				Code:    http.StatusBadRequest,
				Message: "IP_SPACE_EXHAUSTED - IP space of 'projects/test-project/regions/us-central1/subnetworks/default' is exhausted.",
			},
			want: true,
		},
		{
			desc: "other 400 error",
			err: &googleapi.Error{
				Code:    http.StatusBadRequest,
				Message: "Some other error",
			},
			want: false,
		},
		{
			desc: "ip space exhausted text without a 400 is not an ip space exhausted error",
			err:  fmt.Errorf("IP_SPACE_EXHAUSTED - IP space of 'projects/test-project/regions/us-central1/subnetworks/default' is exhausted."),
			want: false,
		},
		{desc: "non-googleapi error", err: fmt.Errorf("some other error"), want: false},
		{desc: "nil", err: nil, want: false},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			if got := IsIPSpaceExhaustedError(tc.err); got != tc.want {
				t.Errorf("IsIPSpaceExhaustedError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestIsFirewallPortsLimitExceededError(t *testing.T) {
	testCases := []struct {
		desc string
		err  error
		want bool
	}{
		{
			desc: "allowed ports too large",
			err: &googleapi.Error{
				Code:    http.StatusRequestEntityTooLarge,
				Message: "Value for field 'resource.allowed[0].ports' is too large: maximum size 100 element(s); actual size 120.",
			},
			want: true,
		},
		{
			desc: "wrapped allowed ports too large",
			err: fmt.Errorf("wrapped: %w", &googleapi.Error{
				Code:    http.StatusRequestEntityTooLarge,
				Message: "Value for field 'resource.allowed[1].ports' is too large: maximum size 100 element(s); actual size 101.",
			}),
			want: true,
		},
		{
			desc: "denied ports too large is not matched",
			err: &googleapi.Error{
				Code:    http.StatusRequestEntityTooLarge,
				Message: "Value for field 'resource.denied[0].ports' is too large: maximum size 100 element(s); actual size 120.",
			},
			want: false,
		},
		{
			desc: "other 413 error",
			err: &googleapi.Error{
				Code:    http.StatusRequestEntityTooLarge,
				Message: "Value for field 'resource.sourceRanges' is too large.",
			},
			want: false,
		},
		{
			desc: "allowed ports message with a different code",
			err: &googleapi.Error{
				Code:    http.StatusBadRequest,
				Message: "Value for field 'resource.allowed[0].ports' is too large: maximum size 100 element(s); actual size 120.",
			},
			want: false,
		},
		{
			desc: "allowed ports message without googleapi error",
			err:  fmt.Errorf("Value for field 'resource.allowed[0].ports' is too large: maximum size 100 element(s); actual size 120."),
			want: false,
		},
		{desc: "nil", err: nil, want: false},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			if got := IsFirewallPortsLimitExceededError(tc.err); got != tc.want {
				t.Errorf("IsFirewallPortsLimitExceededError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestGetErrorType(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		desc    string
		err     error
		errType string
	}{
		{desc: "nil error", err: nil},
		{desc: "Forbidden googleapi error", err: &googleapi.Error{Code: http.StatusForbidden}, errType: http.StatusText(http.StatusForbidden)},
		{desc: "Forbidden googleapi error wrapped", err: fmt.Errorf("Got error: %w", &googleapi.Error{Code: http.StatusForbidden}), errType: http.StatusText(http.StatusForbidden)},
		{desc: "k8s notFound error", err: k8serrors.NewNotFound(schema.GroupResource{}, ""), errType: "k8s " + string(v1.StatusReasonNotFound)},
		{desc: "k8s notFound error wrapped", err: fmt.Errorf("Got error: %w", k8serrors.NewNotFound(schema.GroupResource{}, "")), errType: "k8s " + string(v1.StatusReasonNotFound)},
		{desc: "k8s notFound error embedded with %v", err: fmt.Errorf("Got error: %v", k8serrors.NewNotFound(schema.GroupResource{}, "")), errType: ""},
		{desc: "unknown error", err: fmt.Errorf("Got unknown error"), errType: ""},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			if errType := GetErrorType(tc.err); errType != tc.errType {
				t.Errorf("Unexpected errType %q, want %q", errType, tc.errType)
			}
		})
	}
}

func TestUnsupportedLoadBalancingSchemeError(t *testing.T) {
	customErr := NewUnsupportedLoadBalancingSchemeError("fr-name", "EXTERNAL", []string{"INTERNAL", "INTERNAL_MANAGED"})

	testCases := []struct {
		desc string
		err  error
		want bool
	}{
		{
			desc: "nil error",
			err:  nil,
			want: false,
		},
		{
			desc: "direct custom error",
			err:  customErr,
			want: true,
		},
		{
			desc: "wrapped custom error",
			err:  fmt.Errorf("wrapped: %w", customErr),
			want: true,
		},
		{
			desc: "wrapped in UserError",
			err:  NewUserError(customErr),
			want: true,
		},
		{
			desc: "wrapped in UserError and then fmt.Errorf",
			err:  fmt.Errorf("wrapped: %w", NewUserError(customErr)),
			want: true,
		},
		{
			desc: "joined with other errors",
			err:  errors.Join(errors.New("generic error"), customErr),
			want: true,
		},
		{
			desc: "joined and wrapped in UserError",
			err:  NewUserError(errors.Join(errors.New("generic error"), customErr)),
			want: true,
		},
		{
			desc: "other error",
			err:  errors.New("other error"),
			want: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			if got := IsUnsupportedLoadBalancingSchemeError(tc.err); got != tc.want {
				t.Errorf("IsUnsupportedLoadBalancingSchemeError() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestUnsupportedProtocolError(t *testing.T) {
	customErr := NewUnsupportedProtocolError("fr-name", "UAUDP", []string{"TCP", "UDP"})

	testCases := []struct {
		desc string
		err  error
		want bool
	}{
		{
			desc: "nil error",
			err:  nil,
			want: false,
		},
		{
			desc: "direct custom error",
			err:  customErr,
			want: true,
		},
		{
			desc: "wrapped custom error",
			err:  fmt.Errorf("wrapped: %w", customErr),
			want: true,
		},
		{
			desc: "wrapped in UserError",
			err:  NewUserError(customErr),
			want: true,
		},
		{
			desc: "wrapped in UserError and then fmt.Errorf",
			err:  fmt.Errorf("wrapped: %w", NewUserError(customErr)),
			want: true,
		},
		{
			desc: "joined with other errors",
			err:  errors.Join(errors.New("generic error"), customErr),
			want: true,
		},
		{
			desc: "joined and wrapped in UserError",
			err:  NewUserError(errors.Join(errors.New("generic error"), customErr)),
			want: true,
		},
		{
			desc: "other error",
			err:  errors.New("other error"),
			want: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			if got := IsUnsupportedProtocolError(tc.err); got != tc.want {
				t.Errorf("IsUnsupportedProtocolError() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestBackendNotAttachedError(t *testing.T) {
	customErr := NewBackendNotAttachedError("test-backend-service")

	testCases := []struct {
		desc string
		err  error
		want bool
	}{
		{
			desc: "nil error",
			err:  nil,
			want: false,
		},
		{
			desc: "direct error",
			err:  customErr,
			want: true,
		},
		{
			desc: "wrapped in fmt.Errorf",
			err:  fmt.Errorf("wrapped: %w", customErr),
			want: true,
		},
		{
			desc: "wrapped in UserError",
			err:  NewUserError(customErr),
			want: true,
		},
		{
			desc: "wrapped in UserError and then fmt.Errorf",
			err:  fmt.Errorf("wrapped: %w", NewUserError(customErr)),
			want: true,
		},
		{
			desc: "joined with other errors",
			err:  errors.Join(errors.New("generic error"), customErr),
			want: true,
		},
		{
			desc: "joined and wrapped in UserError",
			err:  NewUserError(errors.Join(errors.New("generic error"), customErr)),
			want: true,
		},
		{
			desc: "other error",
			err:  errors.New("other error"),
			want: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			if got := IsBackendNotAttachedError(tc.err); got != tc.want {
				t.Errorf("IsBackendNotAttachedError() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIPFamilyMismatchError(t *testing.T) {
	customErr := NewIPFamilyMismatchError("fr-ipv6", corev1.IPv6Protocol)
	wantMsg := "forwarding rule fr-ipv6 has IP family IPv6, which is not enabled on the service"
	if customErr.Error() != wantMsg {
		t.Errorf("IPFamilyMismatchError.Error() = %q, want %q", customErr.Error(), wantMsg)
	}

	testCases := []struct {
		desc string
		err  error
		want bool
	}{
		{
			desc: "nil error",
			err:  nil,
			want: false,
		},
		{
			desc: "direct error",
			err:  customErr,
			want: true,
		},
		{
			desc: "wrapped in fmt.Errorf",
			err:  fmt.Errorf("wrapped: %w", customErr),
			want: true,
		},
		{
			desc: "wrapped in UserError",
			err:  NewUserError(customErr),
			want: true,
		},
		{
			desc: "wrapped in UserError and then fmt.Errorf",
			err:  fmt.Errorf("wrapped: %w", NewUserError(customErr)),
			want: true,
		},
		{
			desc: "joined with other errors",
			err:  errors.Join(errors.New("generic error"), customErr),
			want: true,
		},
		{
			desc: "joined and wrapped in UserError",
			err:  NewUserError(errors.Join(errors.New("generic error"), customErr)),
			want: true,
		},
		{
			desc: "other error",
			err:  errors.New("other error"),
			want: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			if got := IsIPFamilyMismatchError(tc.err); got != tc.want {
				t.Errorf("IsIPFamilyMismatchError() = %v, want %v", got, tc.want)
			}
		})
	}
}

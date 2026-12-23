// Package gcpcred holds a workspace's or a project's Google Cloud settings
// for workload identity federation:
// the federation's provider and the service accounts that plans and
// applies impersonate. The organization's owners set them with
// administrative commands; plan and apply each need their own
// service account.
package gcpcred

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/hirokimatsueda/statecairn/internal/idtoken"
)

// The patterns keep the values to safe characters and the shapes Google
// documents (the provider's name as projects/NUMBER/locations/global/
// workloadIdentityPools/POOL/providers/PROVIDER, a user-managed service
// account's email). They are not Google's exact rules on IDs: Google
// refuses what it does not accept.
var (
	providerPattern       = regexp.MustCompile(`^projects/[0-9]{1,20}/locations/global/workloadIdentityPools/[a-z0-9-]{1,63}/providers/[a-z0-9-]{1,63}$`)
	serviceAccountPattern = regexp.MustCompile(`^[a-z0-9-]{1,63}@[a-z0-9-]{1,63}\.iam\.gserviceaccount\.com$`)
)

// Config is one target's settings.
type Config struct {
	// ProviderName is the provider's canonical name, without the
	// //iam.googleapis.com/ prefix.
	ProviderName string
	// Audience is the token's aud; empty means DefaultAudience.
	Audience            string
	PlanServiceAccount  string
	ApplyServiceAccount string
}

// Check validates c.
func (c Config) Check() error {
	if !providerPattern.MatchString(c.ProviderName) {
		return errors.New("the provider must be projects/NUMBER/locations/global/workloadIdentityPools/POOL/providers/PROVIDER")
	}
	if c.Audience != "" && (len(c.Audience) > idtoken.MaxAudience ||
		strings.ContainsFunc(c.Audience, func(r rune) bool { return r <= ' ' || r > '~' })) {
		return fmt.Errorf("the audience must be at most %d printable ASCII characters without spaces", idtoken.MaxAudience)
	}
	for _, sa := range []string{c.PlanServiceAccount, c.ApplyServiceAccount} {
		if !serviceAccountPattern.MatchString(sa) {
			return fmt.Errorf("%q is not a service account email (NAME@PROJECT.iam.gserviceaccount.com)", sa)
		}
	}
	return nil
}

// DefaultAudience is the audience Google accepts when the provider lists
// none: the provider's full resource name, here without the https: prefix.
func (c Config) DefaultAudience() string {
	return "//iam.googleapis.com/" + c.ProviderName
}

// TokenAudience is the aud of the tokens for this target.
func (c Config) TokenAudience() string {
	if c.Audience != "" {
		return c.Audience
	}
	return c.DefaultAudience()
}

// ServiceAccount is the service account a phase impersonates.
func (c Config) ServiceAccount(phase string) (string, error) {
	switch phase {
	case idtoken.PhasePlan:
		return c.PlanServiceAccount, nil
	case idtoken.PhaseApply:
		return c.ApplyServiceAccount, nil
	}
	return "", fmt.Errorf("unknown phase %q", phase)
}

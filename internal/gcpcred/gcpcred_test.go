package gcpcred

import (
	"strings"
	"testing"
)

func valid() Config {
	return Config{
		ProviderName:        "projects/123456789012/locations/global/workloadIdentityPools/statecairn/providers/statecairn-prod",
		PlanServiceAccount:  "tf-plan@example-project.iam.gserviceaccount.com",
		ApplyServiceAccount: "tf-apply@example-project.iam.gserviceaccount.com",
	}
}

func TestCheck(t *testing.T) {
	if err := valid().Check(); err != nil {
		t.Fatal(err)
	}
	withAudience := valid()
	withAudience.Audience = "statecairn.example.com"
	if err := withAudience.Check(); err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(*Config){
		"provider with prefix": func(c *Config) { c.ProviderName = "//iam.googleapis.com/" + c.ProviderName },
		"project ID": func(c *Config) {
			c.ProviderName = strings.Replace(c.ProviderName, "123456789012", "example-project", 1)
		},
		"other location": func(c *Config) { c.ProviderName = strings.Replace(c.ProviderName, "global", "us-central1", 1) },
		"trailing text":  func(c *Config) { c.ProviderName += "/x" },
		"upper case pool": func(c *Config) {
			c.ProviderName = strings.Replace(c.ProviderName, "/statecairn/providers", "/Statecairn/providers", 1)
		},
		"no plan account":      func(c *Config) { c.PlanServiceAccount = "" },
		"default compute":      func(c *Config) { c.ApplyServiceAccount = "123-compute@developer.gserviceaccount.com" },
		"account with newline": func(c *Config) { c.ApplyServiceAccount += "\n" },
		"audience with space":  func(c *Config) { c.Audience = "a b" },
		"long audience":        func(c *Config) { c.Audience = strings.Repeat("a", 257) },
	} {
		c := valid()
		edit(&c)
		if err := c.Check(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestAudienceAndServiceAccount(t *testing.T) {
	c := valid()
	if got := c.TokenAudience(); got != "//iam.googleapis.com/"+c.ProviderName {
		t.Errorf("default audience = %q", got)
	}
	c.Audience = "statecairn.example.com"
	if got := c.TokenAudience(); got != "statecairn.example.com" {
		t.Errorf("audience = %q", got)
	}
	if sa, err := c.ServiceAccount("plan"); err != nil || sa != c.PlanServiceAccount {
		t.Errorf("plan: %q %v", sa, err)
	}
	if sa, err := c.ServiceAccount("apply"); err != nil || sa != c.ApplyServiceAccount {
		t.Errorf("apply: %q %v", sa, err)
	}
	if _, err := c.ServiceAccount("destroy"); err == nil {
		t.Error("unknown phase accepted")
	}
}

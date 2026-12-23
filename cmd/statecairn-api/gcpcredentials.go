package main

import (
	"bufio"
	"context"
	"crypto/rsa"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/gcpcred"
	"github.com/hirokimatsueda/statecairn/internal/idtoken"
	"github.com/jackc/pgx/v5"
)

// Google Cloud settings of workspaces and projects:
// the organization's owners set
// them with these commands, and every change is audited. gcp-jwks turns
// the signing key's public key into the JWKS to upload to Google.

func gcpAudit(c gcpcred.Config) map[string]any {
	return map[string]any{"provider": c.ProviderName, "audience": c.Audience,
		"plan_service_account": c.PlanServiceAccount, "apply_service_account": c.ApplyServiceAccount}
}

// runSetGCPCredentials creates or replaces the settings of a workspace or
// a project.
func runSetGCPCredentials(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("set-gcp-credentials", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("workspace", "", "ID of the workspace (ws-…)")
	prj := fs.String("project", "", "ID of the project (prj-…)")
	var c gcpcred.Config
	fs.StringVar(&c.ProviderName, "provider", "", "the workload identity pool provider: projects/NUMBER/locations/global/workloadIdentityPools/POOL/providers/PROVIDER")
	fs.StringVar(&c.PlanServiceAccount, "plan-service-account", "", "email of the service account plans impersonate (read-only)")
	fs.StringVar(&c.ApplyServiceAccount, "apply-service-account", "", "email of the service account applies impersonate")
	fs.StringVar(&c.Audience, "audience", "", "the token's audience, if the provider lists allowed audiences (default: the provider's resource name)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if (*ws == "") == (*prj == "") || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	if err := c.Check(); err != nil {
		return err
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		column, targetID, orgID, err := policyTarget(ctx, tx, *ws, *prj)
		if err != nil {
			return err
		}
		var old gcpcred.Config
		err = tx.QueryRow(ctx, `SELECT provider_name, coalesce(audience, ''), plan_service_account, apply_service_account
FROM gcp_credentials WHERE `+column+` = $1 FOR UPDATE`, targetID).Scan(&old.ProviderName, &old.Audience, &old.PlanServiceAccount, &old.ApplyServiceAccount)
		target := column[:len(column)-3]
		details := map[string]any{"target_type": target, "target_id": targetID, "to": gcpAudit(c), "source": "cli"}
		var audience *string
		if c.Audience != "" {
			audience = &c.Audience
		}
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			if _, err := tx.Exec(ctx, `INSERT INTO gcp_credentials (organization_id, `+column+`, provider_name, audience, plan_service_account, apply_service_account)
VALUES ($1, $2, $3, $4, $5, $6)`, orgID, targetID, c.ProviderName, audience, c.PlanServiceAccount, c.ApplyServiceAccount); err != nil {
				return err
			}
		case err != nil:
			return err
		case old == c:
			return nil
		default:
			details["from"] = gcpAudit(old)
			if _, err := tx.Exec(ctx, `UPDATE gcp_credentials SET provider_name = $2, audience = $3, plan_service_account = $4,
  apply_service_account = $5, updated_at = now() WHERE `+column+` = $1`, targetID, c.ProviderName, audience, c.PlanServiceAccount, c.ApplyServiceAccount); err != nil {
				return err
			}
		}
		return audit.Record(ctx, tx, audit.Entry{OrganizationID: orgID, PrincipalID: audit.System, Action: "gcp_credentials.set",
			TargetType: target, TargetID: targetID, Outcome: audit.Success, Details: details})
	})
}

// runDeleteGCPCredentials removes the settings of a workspace or a
// project.
func runDeleteGCPCredentials(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("delete-gcp-credentials", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("workspace", "", "ID of the workspace (ws-…)")
	prj := fs.String("project", "", "ID of the project (prj-…)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if (*ws == "") == (*prj == "") || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		column, targetID, orgID, err := policyTarget(ctx, tx, *ws, *prj)
		if err != nil {
			return err
		}
		var old gcpcred.Config
		err = tx.QueryRow(ctx, `DELETE FROM gcp_credentials WHERE `+column+` = $1
RETURNING provider_name, coalesce(audience, ''), plan_service_account, apply_service_account`, targetID).
			Scan(&old.ProviderName, &old.Audience, &old.PlanServiceAccount, &old.ApplyServiceAccount)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%s has no Google Cloud settings", targetID)
		} else if err != nil {
			return err
		}
		target := column[:len(column)-3]
		return audit.Record(ctx, tx, audit.Entry{OrganizationID: orgID, PrincipalID: audit.System, Action: "gcp_credentials.delete",
			TargetType: target, TargetID: targetID, Outcome: audit.Success,
			Details: map[string]any{"target_type": target, "target_id": targetID, "from": gcpAudit(old), "source": "cli"}})
	})
}

// runListGCPCredentials prints an organization's settings, one a line.
func runListGCPCredentials(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("list-gcp-credentials", flag.ContinueOnError)
	fs.SetOutput(stderr)
	org := fs.String("organization", "", "name of the organization")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *org == "" || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	rows, err := conn.Query(ctx, `SELECT coalesce(g.workspace_id, g.project_id), g.provider_name, coalesce(g.audience, ''), g.plan_service_account, g.apply_service_account
FROM gcp_credentials g JOIN organizations o ON o.id = g.organization_id WHERE o.name = $1 ORDER BY 1`, *org)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var target string
		var c gcpcred.Config
		if err := rows.Scan(&target, &c.ProviderName, &c.Audience, &c.PlanServiceAccount, &c.ApplyServiceAccount); err != nil {
			return err
		}
		if _, err := fmt.Fprintf(stdout, "%s provider=%s audience=%s plan=%s apply=%s\n",
			target, c.ProviderName, c.TokenAudience(), c.PlanServiceAccount, c.ApplyServiceAccount); err != nil {
			return err
		}
	}
	return rows.Err()
}

// runGCPJWKS reads public keys, one a line, in the form
// `aws kms get-public-key --query PublicKey --output text` prints them
// (base64 of the DER SubjectPublicKeyInfo), and writes their JWKS. It
// calls no AWS API: the operator fetches the keys with their own
// credentials.
func runGCPJWKS(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("gcp-jwks", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	var keys []*rsa.PublicKey
	sc := bufio.NewScanner(io.LimitReader(stdin, 64<<10))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		der, err := base64.StdEncoding.DecodeString(line)
		if err != nil {
			return fmt.Errorf("line %d is not base64", len(keys)+1)
		}
		k, err := idtoken.ParsePublicKey(der)
		if err != nil {
			return err
		}
		keys = append(keys, k)
	}
	if err := sc.Err(); err != nil {
		return err
	}
	b, err := idtoken.JWKS(keys...)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "%s\n", b)
	return err
}

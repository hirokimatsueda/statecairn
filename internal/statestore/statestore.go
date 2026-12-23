// Package statestore keeps State and JSON State encrypted in an object
// store. Each object is sealed with its
// own data key (internal/envelope) under the object's identity, and stored
// at a key made only of IDs.
package statestore

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/hirokimatsueda/statecairn/internal/awsapi"
	"github.com/hirokimatsueda/statecairn/internal/envelope"
)

// MaxObject bounds one State or JSON State body (64 MiB).
const MaxObject = 64 << 20

// envelopeOverhead bounds what sealing adds: the header with a key ARN and
// a wrapped key, the nonce and the tag.
const envelopeOverhead = 16 << 10

// Blobs is an object store; *awsapi.S3 implements it.
type Blobs interface {
	Put(ctx context.Context, key string, body []byte) error
	Get(ctx context.Context, key string, max int64) ([]byte, error)
	Delete(ctx context.Context, key string) error
}

// Store seals objects with Envelope and keeps them in Blobs.
type Store struct {
	blobs Blobs
	env   *envelope.Envelope
}

// New returns a Store.
func New(blobs Blobs, env *envelope.Envelope) (*Store, error) {
	if blobs == nil || env == nil {
		return nil, errors.New("statestore: blobs and envelope are required")
	}
	return &Store{blobs: blobs, env: env}, nil
}

// Kind is what an object is. Its value is the encryption context's sc-kind.
type Kind string

// The kinds of object kept here.
const (
	State     Kind = "state"
	JSONState Kind = "state-json"
	// Config is a configuration version's tar.gz.
	Config Kind = "config"
	// PlanFile and PlanJSON are a plan's artifacts, the plan file and
	// terraform show -json of it. The ID is
	// the plan's (plan-…).
	PlanFile Kind = "plan-file"
	PlanJSON Kind = "plan-json"
)

func (k Kind) place() (prefix, suffix string, err error) {
	switch k {
	case State:
		return "state/", ".tfstate", nil
	case JSONState:
		return "state/", ".json", nil
	case Config:
		return "config/", ".tar.gz", nil
	case PlanFile:
		return "plan/", ".bin", nil
	case PlanJSON:
		return "plan/", ".json", nil
	}
	return "", "", fmt.Errorf("statestore: unknown kind %q", k)
}

// Object names one stored object: a State or JSON State of a state
// version (ID sv-…), the archive of a configuration version (cv-…), or
// a plan's artifact (plan-…).
type Object struct {
	Org, Workspace, ID string
	Kind               Kind
}

func (o Object) key() (string, error) {
	prefix, suffix, err := o.Kind.place()
	if err != nil {
		return "", err
	}
	return prefix + o.Org + "/" + o.Workspace + "/" + o.ID + suffix, nil
}

// kinds are every Kind, for ParseKey.
var kinds = []Kind{State, JSONState, Config, PlanFile, PlanJSON}

// Prefixes are the key prefixes objects are stored under, for listing
// them.
func Prefixes() []string { return []string{"state/", "config/", "plan/"} }

// ParseKey returns the object stored at key. It fails for a key Put could
// not have made.
func ParseKey(key string) (Object, error) {
	for _, k := range kinds {
		prefix, suffix, _ := k.place()
		mid, ok := strings.CutPrefix(key, prefix)
		if !ok {
			continue
		}
		if mid, ok = strings.CutSuffix(mid, suffix); !ok {
			continue
		}
		parts := strings.Split(mid, "/")
		if len(parts) != 3 {
			continue
		}
		o := Object{Org: parts[0], Workspace: parts[1], ID: parts[2], Kind: k}
		if got, err := o.key(); err != nil || got != key {
			continue
		}
		if _, err := o.EncryptionContext(); err != nil {
			continue
		}
		return o, nil
	}
	return Object{}, fmt.Errorf("statestore: %q is not a key of a stored object", key)
}

// EncryptionContext returns the KMS encryption context o is sealed under.
func (o Object) EncryptionContext() (map[string]string, error) {
	return o.context().EncryptionContext()
}

func (o Object) context() envelope.Context {
	return envelope.Context{Org: o.Org, Workspace: o.Workspace, Object: o.ID, Kind: string(o.Kind)}
}

// Put seals body for o and stores it.
func (s *Store) Put(ctx context.Context, o Object, body []byte) error {
	if len(body) > MaxObject {
		return fmt.Errorf("statestore: object larger than %d bytes", MaxObject)
	}
	key, err := o.key()
	if err != nil {
		return err
	}
	sealed, err := s.env.Seal(ctx, o.context(), body)
	if err != nil {
		return err
	}
	return s.blobs.Put(ctx, key, sealed)
}

// Outputs is the encryption context kind of a state version's output
// values, which are kept in the database as one envelope per version.
const Outputs = "output"

// SealOutputs seals the output values of a state version.
func (s *Store) SealOutputs(ctx context.Context, org, workspace, stateVersion string, values []byte) ([]byte, error) {
	return s.env.Seal(ctx, envelope.Context{Org: org, Workspace: workspace, Object: stateVersion, Kind: Outputs}, values)
}

// OpenOutputs opens what SealOutputs sealed for the same version.
func (s *Store) OpenOutputs(ctx context.Context, org, workspace, stateVersion string, sealed []byte) ([]byte, error) {
	return s.env.Open(ctx, envelope.Context{Org: org, Workspace: workspace, Object: stateVersion, Kind: Outputs}, sealed)
}

// Key returns where o is stored, for logs and audit entries when it could
// not be deleted. It holds only IDs.
func (o Object) Key() (string, error) { return o.key() }

// Delete removes o from the object store. A key that holds nothing counts
// as removed: whether S3 answers 204 or 404 for it is not stated in its
// documentation, so both are taken as success.
func (s *Store) Delete(ctx context.Context, o Object) error {
	key, err := o.key()
	if err != nil {
		return err
	}
	err = s.blobs.Delete(ctx, key)
	var ae *awsapi.Error
	if errors.Is(err, awsapi.ErrNotFound) || (errors.As(err, &ae) && ae.Status == 404) {
		return nil
	}
	return err
}

// Get reads and opens o.
func (s *Store) Get(ctx context.Context, o Object) ([]byte, error) {
	key, err := o.key()
	if err != nil {
		return nil, err
	}
	sealed, err := s.blobs.Get(ctx, key, MaxObject+envelopeOverhead)
	if err != nil {
		return nil, err
	}
	return s.env.Open(ctx, o.context(), sealed)
}

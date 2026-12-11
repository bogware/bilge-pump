package secret

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sync"

	sm "cloud.google.com/go/secretmanager/apiv1"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
)

var gcpSecretRE = regexp.MustCompile(`^projects/[^/]+/(locations/[^/]+/)?secrets/[^/]+(/versions/[^/]+)?$`)

// normalizeGCPSecret validates and appends "/versions/latest" when no
// version is given.
func normalizeGCPSecret(v string) (string, error) {
	m := gcpSecretRE.FindStringSubmatch(v)
	if m == nil {
		return "", errors.New("gcp-sm reference must look like gcp-sm:projects/P/secrets/S[/versions/V]")
	}
	if m[2] == "" {
		v += "/versions/latest"
	}
	return v, nil
}

// gcpSMBackend resolves Google Secret Manager references using Application
// Default Credentials.
type gcpSMBackend struct {
	once   sync.Once
	client *sm.Client
	err    error
}

func (b *gcpSMBackend) Resolve(ctx context.Context, v string) (string, error) {
	name, err := normalizeGCPSecret(v)
	if err != nil {
		return "", err
	}
	b.once.Do(func() {
		// The client outlives ctx; use a background context for dialing.
		b.client, b.err = sm.NewClient(context.Background())
	})
	if b.err != nil {
		return "", fmt.Errorf("secret manager client: %w", b.err)
	}
	resp, err := b.client.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{Name: name})
	if err != nil {
		return "", fmt.Errorf("google secret manager: %w", err)
	}
	if resp.Payload == nil {
		return "", errors.New("google secret manager returned an empty payload")
	}
	return string(resp.Payload.Data), nil
}

func init() { Register("gcp-sm", &gcpSMBackend{}) }

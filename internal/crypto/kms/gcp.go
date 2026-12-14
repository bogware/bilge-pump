package kms

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sync"

	gkms "cloud.google.com/go/kms/apiv1"
	"cloud.google.com/go/kms/apiv1/kmspb"
	"google.golang.org/api/option"

	"github.com/bogware/bilge-pump/internal/config"
)

var gcpKeyRE = regexp.MustCompile(`^(projects/[^/]+/locations/[^/]+/keyRings/[^/]+/cryptoKeys/[^/]+)(/cryptoKeyVersions/[^/]+)?$`)

// parseGCPKeyName validates a Cloud KMS key resource name and returns the
// crypto key name (Decrypt does not accept a version).
func parseGCPKeyName(name string) (string, error) {
	m := gcpKeyRE.FindStringSubmatch(name)
	if m == nil {
		return "", fmt.Errorf("keyId %q must be a Cloud KMS key name: projects/P/locations/L/keyRings/R/cryptoKeys/K", name)
	}
	return m[1], nil
}

// gcpWrapper wraps with Cloud KMS symmetric Encrypt/Decrypt using
// additional authenticated data "bilge-pump". Credentials come from the
// configured JSON (service account / external account) or ADC.
type gcpWrapper struct {
	keyName   string
	cryptoKey string
	credRef   config.SecretRef
	secrets   SecretFunc

	once   sync.Once
	client *gkms.KeyManagementClient
	err    error
}

func newGCP(_ context.Context, w config.KeyWrapper, secrets SecretFunc) (*gcpWrapper, error) {
	ck, err := parseGCPKeyName(w.KeyID)
	if err != nil {
		return nil, err
	}
	return &gcpWrapper{keyName: w.KeyID, cryptoKey: ck, credRef: w.GCPCredentials, secrets: secrets}, nil
}

func (g *gcpWrapper) Type() string { return "gcp-kms" }
func (g *gcpWrapper) ID() string   { return "gcp-kms:" + g.keyName }

func (g *gcpWrapper) kms(ctx context.Context) (*gkms.KeyManagementClient, error) {
	g.once.Do(func() {
		var opts []option.ClientOption
		if g.credRef != "" {
			if g.secrets == nil {
				g.err = errors.New("no secret resolver configured")
				return
			}
			js, err := g.secrets(ctx, g.credRef)
			if err != nil {
				g.err = err
				return
			}
			opts = append(opts, option.WithAuthCredentialsJSON(option.ServiceAccount, []byte(js)))
		}
		g.client, g.err = gkms.NewKeyManagementClient(ctx, opts...)
		if g.err != nil {
			g.err = fmt.Errorf("creating Cloud KMS client: %w", g.err)
		}
	})
	return g.client, g.err
}

func (g *gcpWrapper) Wrap(ctx context.Context, plaintext []byte) ([]byte, error) {
	c, err := g.kms(ctx)
	if err != nil {
		return nil, err
	}
	resp, err := c.Encrypt(ctx, &kmspb.EncryptRequest{Name: g.keyName, Plaintext: plaintext, AdditionalAuthenticatedData: []byte(aad)})
	if err != nil {
		return nil, fmt.Errorf("cloud kms encrypt: %w", err)
	}
	return resp.Ciphertext, nil
}

func (g *gcpWrapper) Unwrap(ctx context.Context, ciphertext []byte) ([]byte, error) {
	c, err := g.kms(ctx)
	if err != nil {
		return nil, err
	}
	resp, err := c.Decrypt(ctx, &kmspb.DecryptRequest{Name: g.cryptoKey, Ciphertext: ciphertext, AdditionalAuthenticatedData: []byte(aad)})
	if err != nil {
		return nil, fmt.Errorf("cloud kms decrypt: %w", err)
	}
	return resp.Plaintext, nil
}

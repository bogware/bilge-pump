package kms

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/security/keyvault/azkeys"

	"github.com/bogware/bilge-pump/internal/config"
)

// AzureCloud maps a config cloud name to an SDK cloud configuration.
func AzureCloud(name string) (cloud.Configuration, error) {
	switch strings.ToLower(name) {
	case "", "azurepublic", "azurecloud", "public":
		return cloud.AzurePublic, nil
	case "azuregovernment", "azureusgovernment", "government":
		return cloud.AzureGovernment, nil
	case "azurechina", "azurechinacloud", "china":
		return cloud.AzureChina, nil
	default:
		return cloud.Configuration{}, fmt.Errorf("unknown Azure cloud %q (valid: AzurePublic, AzureGovernment, AzureChina)", name)
	}
}

// AzureCredential builds an Entra ID token credential from config. It
// supports the token-based methods: service-principal, certificate,
// managed-identity, workload-identity, azure-cli and default (also used when
// Method is empty). Storage-only methods (shared-key, sas,
// connection-string) and pat are not token credentials and return an error.
func AzureCredential(ctx context.Context, a config.AzureAuth, secrets SecretFunc) (azcore.TokenCredential, error) {
	cl, err := AzureCloud(a.Cloud)
	if err != nil {
		return nil, err
	}
	co := azcore.ClientOptions{Cloud: cl}
	resolve := func(r config.SecretRef) (string, error) {
		if r == "" {
			return "", nil
		}
		if secrets == nil {
			return "", errors.New("no secret resolver configured")
		}
		return secrets(ctx, r)
	}
	switch a.Method {
	case "", "default":
		return azidentity.NewDefaultAzureCredential(&azidentity.DefaultAzureCredentialOptions{ClientOptions: co, TenantID: a.TenantID})
	case "service-principal":
		if a.TenantID == "" || a.ClientID == "" {
			return nil, errors.New("tenantId and clientId are required for service-principal")
		}
		s, err := resolve(a.ClientSecret)
		if err != nil {
			return nil, err
		}
		if s == "" {
			return nil, errors.New("clientSecret is required for service-principal")
		}
		return azidentity.NewClientSecretCredential(a.TenantID, a.ClientID, s, &azidentity.ClientSecretCredentialOptions{ClientOptions: co})
	case "certificate":
		if a.TenantID == "" || a.ClientID == "" {
			return nil, errors.New("tenantId and clientId are required for certificate auth")
		}
		data, err := resolve(a.Certificate)
		if err != nil {
			return nil, err
		}
		if data == "" {
			return nil, errors.New("certificate is required for certificate auth")
		}
		pw, err := resolve(a.CertificatePassword)
		if err != nil {
			return nil, err
		}
		var pwb []byte
		if pw != "" {
			pwb = []byte(pw)
		}
		certs, key, err := azidentity.ParseCertificates([]byte(data), pwb)
		if err != nil {
			return nil, fmt.Errorf("parsing client certificate: %w", err)
		}
		return azidentity.NewClientCertificateCredential(a.TenantID, a.ClientID, certs, key, &azidentity.ClientCertificateCredentialOptions{ClientOptions: co})
	case "managed-identity":
		o := &azidentity.ManagedIdentityCredentialOptions{ClientOptions: co}
		if a.ClientID != "" {
			o.ID = azidentity.ClientID(a.ClientID)
		}
		return azidentity.NewManagedIdentityCredential(o)
	case "workload-identity":
		return azidentity.NewWorkloadIdentityCredential(&azidentity.WorkloadIdentityCredentialOptions{
			ClientOptions: co,
			TenantID:      a.TenantID,
			ClientID:      a.ClientID,
			TokenFilePath: a.FederatedTokenFile,
		})
	case "azure-cli":
		return azidentity.NewAzureCLICredential(&azidentity.AzureCLICredentialOptions{TenantID: a.TenantID})
	default:
		return nil, fmt.Errorf("auth method %q does not provide an Entra ID token credential", a.Method)
	}
}

// azureKeyRef is a parsed Key Vault key URL.
type azureKeyRef struct {
	vaultURL string
	name     string
	version  string
}

// parseAzureKeyURL parses https://VAULT.vault.azure.net/keys/NAME[/VERSION]
// (also managed HSM and sovereign cloud hosts).
func parseAzureKeyURL(raw string) (azureKeyRef, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return azureKeyRef{}, fmt.Errorf("keyId %q must be a Key Vault key URL like https://VAULT.vault.azure.net/keys/NAME[/VERSION]", raw)
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 2 || len(parts) > 3 || parts[0] != "keys" || parts[1] == "" {
		return azureKeyRef{}, fmt.Errorf("keyId %q must be a Key Vault key URL like https://VAULT.vault.azure.net/keys/NAME[/VERSION]", raw)
	}
	r := azureKeyRef{vaultURL: "https://" + u.Host, name: parts[1]}
	if len(parts) == 3 {
		r.version = parts[2]
	}
	return r, nil
}

// azureWrapper wraps with Key Vault WrapKey/UnwrapKey (RSA-OAEP-256). The
// key version used for wrapping is recorded in the ciphertext envelope so
// unwrapping keeps working after the key is rotated in Key Vault.
type azureWrapper struct {
	raw  string
	ref  azureKeyRef
	auth config.AzureAuth

	secrets SecretFunc
	once    sync.Once
	client  *azkeys.Client
	err     error
}

// azureEnvelope is the stored ciphertext format.
type azureEnvelope struct {
	Version    string `json:"v"`
	Algorithm  string `json:"alg"`
	Ciphertext []byte `json:"ct"`
}

func newAzure(_ context.Context, w config.KeyWrapper, secrets SecretFunc) (*azureWrapper, error) {
	ref, err := parseAzureKeyURL(w.KeyID)
	if err != nil {
		return nil, err
	}
	aw := &azureWrapper{raw: w.KeyID, ref: ref, secrets: secrets}
	if w.Azure != nil {
		aw.auth = *w.Azure
	}
	return aw, nil
}

func (a *azureWrapper) Type() string { return "azure-keyvault" }
func (a *azureWrapper) ID() string   { return "azure-keyvault:" + a.raw }

func (a *azureWrapper) keys(ctx context.Context) (*azkeys.Client, error) {
	a.once.Do(func() {
		cred, err := AzureCredential(ctx, a.auth, a.secrets)
		if err != nil {
			a.err = fmt.Errorf("azure credential: %w", err)
			return
		}
		cl, _ := AzureCloud(a.auth.Cloud)
		a.client, a.err = azkeys.NewClient(a.ref.vaultURL, cred, &azkeys.ClientOptions{
			ClientOptions: policy.ClientOptions{Cloud: cl},
		})
	})
	return a.client, a.err
}

func (a *azureWrapper) Wrap(ctx context.Context, plaintext []byte) ([]byte, error) {
	c, err := a.keys(ctx)
	if err != nil {
		return nil, err
	}
	alg := azkeys.EncryptionAlgorithmRSAOAEP256
	resp, err := c.WrapKey(ctx, a.ref.name, a.ref.version, azkeys.KeyOperationParameters{Algorithm: &alg, Value: plaintext}, nil)
	if err != nil {
		return nil, fmt.Errorf("azure key vault wrap: %w", err)
	}
	version := a.ref.version
	if resp.KID != nil && resp.KID.Version() != "" {
		version = resp.KID.Version()
	}
	return json.Marshal(azureEnvelope{Version: version, Algorithm: string(alg), Ciphertext: resp.Result})
}

func (a *azureWrapper) Unwrap(ctx context.Context, ciphertext []byte) ([]byte, error) {
	var env azureEnvelope
	if err := json.Unmarshal(ciphertext, &env); err != nil {
		return nil, fmt.Errorf("invalid azure key vault ciphertext: %w", err)
	}
	c, err := a.keys(ctx)
	if err != nil {
		return nil, err
	}
	alg := azkeys.EncryptionAlgorithm(env.Algorithm)
	if alg == "" {
		alg = azkeys.EncryptionAlgorithmRSAOAEP256
	}
	resp, err := c.UnwrapKey(ctx, a.ref.name, env.Version, azkeys.KeyOperationParameters{Algorithm: &alg, Value: env.Ciphertext}, nil)
	if err != nil {
		return nil, fmt.Errorf("azure key vault unwrap: %w", err)
	}
	return resp.Result, nil
}

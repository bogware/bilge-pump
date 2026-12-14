package azuredevops

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/gitx"
	"github.com/bogware/bilge-pump/internal/redact"
)

// adoScope is the Entra ID resource scope of Azure DevOps.
const adoScope = "499b84ac-1321-427f-aa17-267ca6975798/.default"

// credentialSource authenticates REST calls and git operations.
type credentialSource interface {
	authorizer
	git(ctx context.Context) (gitx.Credentials, error)
	describe() string
}

type patSource struct {
	header string
	token  string
}

func newPATSource(token string) *patSource {
	redact.Register(token)
	h := "Basic " + base64.StdEncoding.EncodeToString([]byte(":"+token))
	redact.Register(h)
	return &patSource{header: h, token: token}
}

func (p *patSource) authorize(_ context.Context, req *http.Request) error {
	req.Header.Set("Authorization", p.header)
	return nil
}

func (p *patSource) git(context.Context) (gitx.Credentials, error) {
	// Any non-empty user name works with a PAT.
	return gitx.Credentials{Username: "bilge-pump", Password: p.token}, nil
}

func (p *patSource) describe() string { return "personal access token" }

type entraSource struct {
	cred   azcore.TokenCredential
	method string
}

func (e *entraSource) token(ctx context.Context) (string, error) {
	tok, err := e.cred.GetToken(ctx, policy.TokenRequestOptions{Scopes: []string{adoScope}})
	if err != nil {
		return "", fmt.Errorf("acquiring Entra ID token (%s): %s", e.method, redact.Error(err))
	}
	redact.Register(tok.Token)
	return tok.Token, nil
}

func (e *entraSource) authorize(ctx context.Context, req *http.Request) error {
	t, err := e.token(ctx)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+t)
	return nil
}

func (e *entraSource) git(ctx context.Context) (gitx.Credentials, error) {
	t, err := e.token(ctx)
	if err != nil {
		return gitx.Credentials{}, err
	}
	return gitx.Credentials{Bearer: t}, nil
}

func (e *entraSource) describe() string { return "Entra ID (" + e.method + ")" }

// cloudConfig maps the configured cloud name.
func cloudConfig(name string) (cloud.Configuration, error) {
	switch name {
	case "", "AzurePublic", "public":
		return cloud.AzurePublic, nil
	case "AzureGovernment", "usgov":
		return cloud.AzureGovernment, nil
	case "AzureChina", "china":
		return cloud.AzureChina, nil
	default:
		return cloud.Configuration{}, fmt.Errorf("unknown azure cloud %q (AzurePublic, AzureGovernment, AzureChina)", name)
	}
}

// newCredentialSource builds the credential source for a source's auth
// configuration.
func newCredentialSource(ctx context.Context, a config.AzureAuth, resolve func(context.Context, config.SecretRef) (string, error)) (credentialSource, error) {
	cc, err := cloudConfig(a.Cloud)
	if err != nil {
		return nil, err
	}
	opts := azcore.ClientOptions{Cloud: cc}
	switch a.Method {
	case "pat":
		tok, err := resolve(ctx, a.Token)
		if err != nil {
			return nil, err
		}
		if tok == "" {
			return nil, errors.New("azure devops PAT is empty")
		}
		return newPATSource(tok), nil
	case "service-principal":
		secret, err := resolve(ctx, a.ClientSecret)
		if err != nil {
			return nil, err
		}
		cred, err := azidentity.NewClientSecretCredential(a.TenantID, a.ClientID, secret, &azidentity.ClientSecretCredentialOptions{ClientOptions: opts})
		if err != nil {
			return nil, fmt.Errorf("service principal credential: %w", err)
		}
		return &entraSource{cred: cred, method: a.Method}, nil
	case "certificate":
		data, err := resolve(ctx, a.Certificate)
		if err != nil {
			return nil, err
		}
		pw, err := resolve(ctx, a.CertificatePassword)
		if err != nil {
			return nil, err
		}
		certs, key, err := azidentity.ParseCertificates([]byte(data), []byte(pw))
		if err != nil {
			return nil, fmt.Errorf("parsing client certificate: %w", err)
		}
		cred, err := azidentity.NewClientCertificateCredential(a.TenantID, a.ClientID, certs, key, &azidentity.ClientCertificateCredentialOptions{ClientOptions: opts})
		if err != nil {
			return nil, fmt.Errorf("certificate credential: %w", err)
		}
		return &entraSource{cred: cred, method: a.Method}, nil
	case "managed-identity":
		mo := &azidentity.ManagedIdentityCredentialOptions{ClientOptions: opts}
		if a.ClientID != "" {
			mo.ID = azidentity.ClientID(a.ClientID)
		}
		cred, err := azidentity.NewManagedIdentityCredential(mo)
		if err != nil {
			return nil, fmt.Errorf("managed identity credential: %w", err)
		}
		return &entraSource{cred: cred, method: a.Method}, nil
	case "workload-identity":
		cred, err := azidentity.NewWorkloadIdentityCredential(&azidentity.WorkloadIdentityCredentialOptions{
			ClientOptions: opts, ClientID: a.ClientID, TenantID: a.TenantID, TokenFilePath: a.FederatedTokenFile,
		})
		if err != nil {
			return nil, fmt.Errorf("workload identity credential: %w", err)
		}
		return &entraSource{cred: cred, method: a.Method}, nil
	case "azure-cli":
		cred, err := azidentity.NewAzureCLICredential(&azidentity.AzureCLICredentialOptions{TenantID: a.TenantID})
		if err != nil {
			return nil, fmt.Errorf("azure cli credential: %w", err)
		}
		return &entraSource{cred: cred, method: a.Method}, nil
	case "default", "":
		cred, err := azidentity.NewDefaultAzureCredential(&azidentity.DefaultAzureCredentialOptions{ClientOptions: opts, TenantID: a.TenantID})
		if err != nil {
			return nil, fmt.Errorf("default azure credential: %w", err)
		}
		return &entraSource{cred: cred, method: "default"}, nil
	default:
		return nil, fmt.Errorf("unsupported azure devops auth method %q", a.Method)
	}
}

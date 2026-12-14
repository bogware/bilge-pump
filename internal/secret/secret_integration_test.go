//go:build integration

package secret

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/redact"
)

// Integration tests against real cloud secret stores, configured only
// through environment variables and skipped when unset. Every reference
// below must resolve to the value of the BILGE_PUMP_IT_SECRET_VALUE variable (the
// value is compared, never printed):
//
//	BILGE_PUMP_IT_SECRET_VALUE      the expected secret value
//	BILGE_PUMP_IT_SECRET_REFS       space-separated references, e.g.
//	                           "aws-sm:ID#field aws-ssm:/name azure-kv:vault/name"
//	BILGE_PUMP_IT_SECRET_BAD_REFS   optional references that must fail to resolve
//
// Cloud credentials come from the default AWS / Azure chains.
func TestIntegrationCloudSecretRefs(t *testing.T) {
	want := os.Getenv("BILGE_PUMP_IT_SECRET_VALUE")
	refs := strings.Fields(os.Getenv("BILGE_PUMP_IT_SECRET_REFS"))
	if want == "" || len(refs) == 0 {
		t.Skip("BILGE_PUMP_IT_SECRET_VALUE / BILGE_PUMP_IT_SECRET_REFS not set")
	}
	ctx := context.Background()
	r := NewResolver()
	for _, ref := range refs {
		t.Run(strings.SplitN(ref, ":", 2)[0], func(t *testing.T) {
			got, err := r.Resolve(ctx, config.SecretRef(ref))
			if err != nil {
				t.Fatalf("resolving %s: %v", ref, err)
			}
			if got != want {
				t.Fatalf("resolving %s: value mismatch (%d bytes, want %d)", ref, len(got), len(want))
			}
			if s := redact.String("x " + got + " y"); strings.Contains(s, want) {
				t.Fatal("resolved value is not registered with the redactor")
			}
		})
	}
	for _, ref := range strings.Fields(os.Getenv("BILGE_PUMP_IT_SECRET_BAD_REFS")) {
		t.Run("bad/"+strings.SplitN(ref, ":", 2)[0], func(t *testing.T) {
			_, err := r.Resolve(ctx, config.SecretRef(ref))
			if err == nil {
				t.Fatalf("%s resolved; want an error", ref)
			}
			if strings.Contains(err.Error(), want) {
				t.Fatal("error leaks the secret value")
			}
		})
	}
}

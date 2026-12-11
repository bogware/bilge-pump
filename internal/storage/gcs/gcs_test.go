package gcs

import (
	"errors"
	"net/http"
	"testing"

	gstorage "cloud.google.com/go/storage"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"

	"github.com/bogware/bilge-pump/internal/storage"
)

func TestCredentialsType(t *testing.T) {
	for in, want := range map[string]option.CredentialsType{
		`{"type":"service_account"}`:  option.ServiceAccount,
		`{"type":"external_account"}`: option.ExternalAccount,
		`{"type":"authorized_user"}`:  option.AuthorizedUser,
	} {
		got, err := CredentialsType([]byte(in))
		if err != nil || got != want {
			t.Errorf("CredentialsType(%s) = %v, %v", in, got, err)
		}
	}
	for _, bad := range []string{`not json`, `{"type":"martian"}`} {
		if _, err := CredentialsType([]byte(bad)); err == nil {
			t.Errorf("CredentialsType(%s) succeeded", bad)
		}
	}
}

func TestMapErr(t *testing.T) {
	if !errors.Is(mapErr(gstorage.ErrObjectNotExist), storage.ErrNotFound) {
		t.Error("ErrObjectNotExist")
	}
	if !errors.Is(mapErr(&googleapi.Error{Code: http.StatusPreconditionFailed}), storage.ErrAlreadyExists) {
		t.Error("412")
	}
	if !errors.Is(mapErr(&googleapi.Error{Code: http.StatusForbidden, Message: "Object is under active Retention"}), storage.ErrImmutable) {
		t.Error("403 retention")
	}
	if errors.Is(mapErr(&googleapi.Error{Code: http.StatusForbidden, Message: "permission denied"}), storage.ErrImmutable) {
		t.Error("plain 403 must not map to ErrImmutable")
	}
	if gcsMode(storage.RetentionCompliance) != "Locked" || gcsMode(storage.RetentionGovernance) != "Unlocked" {
		t.Error("gcsMode")
	}
}

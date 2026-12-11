package s3

import (
	"errors"
	"testing"

	"github.com/aws/smithy-go"

	"github.com/bogware/bilge-pump/internal/storage"
)

func TestEndpoint(t *testing.T) {
	cases := []struct {
		in       string
		insecure bool
		want     string
		err      bool
	}{
		{"", false, "", false},
		{"s3.example.com", false, "https://s3.example.com", false},
		{"https://s3.example.com/", false, "https://s3.example.com", false},
		{"http://127.0.0.1:9000", false, "", true},
		{"http://127.0.0.1:9000", true, "http://127.0.0.1:9000", false},
	}
	for _, c := range cases {
		got, err := Endpoint(c.in, c.insecure)
		if (err != nil) != c.err || got != c.want {
			t.Errorf("Endpoint(%q,%v) = %q, %v", c.in, c.insecure, got, err)
		}
	}
}

func TestMapErr(t *testing.T) {
	for code, want := range map[string]error{
		"NoSuchKey":          storage.ErrNotFound,
		"NotFound":           storage.ErrNotFound,
		"NoSuchBucket":       storage.ErrNotFound,
		"PreconditionFailed": storage.ErrAlreadyExists,
	} {
		err := mapErr(&smithy.GenericAPIError{Code: code, Message: "x"})
		if !errors.Is(err, want) {
			t.Errorf("mapErr(%s) = %v, want %v", code, err, want)
		}
	}
	other := &smithy.GenericAPIError{Code: "SlowDown"}
	if err := mapErr(other); errors.Is(err, storage.ErrNotFound) || errors.Is(err, storage.ErrAlreadyExists) {
		t.Errorf("unexpected mapping for SlowDown: %v", err)
	}
	if !isAccessDenied(&smithy.GenericAPIError{Code: "AccessDenied"}) {
		t.Error("AccessDenied not detected")
	}
}

func TestLockModes(t *testing.T) {
	if fromLockMode("COMPLIANCE") != storage.RetentionCompliance || fromLockMode("GOVERNANCE") != storage.RetentionGovernance || fromLockMode("") != storage.RetentionNone {
		t.Fatal("fromLockMode")
	}
	if _, m := toLockMode(storage.RetentionCompliance); m != "COMPLIANCE" {
		t.Fatal("toLockMode compliance")
	}
	if _, m := toLockMode(storage.RetentionGovernance); m != "GOVERNANCE" {
		t.Fatal("toLockMode governance")
	}
}

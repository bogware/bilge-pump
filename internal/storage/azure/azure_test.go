package azure

import (
	"errors"
	"net/http"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/storage"
)

func TestMetaKeyRoundTrip(t *testing.T) {
	for _, k := range []string{"bilge-codec", "unit", "a_b", "x.y", "UPPER", "k9"} {
		enc := EncodeMetaKey(k)
		for _, c := range enc {
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' {
				t.Fatalf("EncodeMetaKey(%q) = %q has invalid char %q", k, enc, c)
			}
		}
		dec, ok := DecodeMetaKey(enc)
		want := k
		if k == "UPPER" {
			want = "upper" // Azure and S3 metadata keys are case-insensitive
		}
		if !ok || dec != want {
			t.Errorf("round trip %q -> %q -> %q", k, enc, dec)
		}
	}
	if _, ok := DecodeMetaKey("foreign"); ok {
		t.Error("foreign key decoded")
	}
	if EncodeMetaKey("bilge-codec") != "bm_bilge_2dcodec" {
		t.Errorf("unexpected encoding %q", EncodeMetaKey("bilge-codec"))
	}
}

func TestMetaValueRoundTrip(t *testing.T) {
	for _, v := range []string{"zstd+age", "ünï", "line\nbreak", "~u:literal", ""} {
		if got := decodeMetaValue(encodeMetaValue(v)); got != v {
			t.Errorf("value %q -> %q", v, got)
		}
	}
}

func TestContainerURL(t *testing.T) {
	cases := []struct {
		cfg  config.AzureStorage
		want string
	}{
		{config.AzureStorage{AccountName: "acct", Container: "c"}, "https://acct.blob.core.windows.net/c"},
		{config.AzureStorage{AccountName: "acct", Container: "c", Auth: config.AzureAuth{Cloud: "AzureGovernment"}}, "https://acct.blob.core.usgovcloudapi.net/c"},
		{config.AzureStorage{AccountName: "acct", Container: "c", Auth: config.AzureAuth{Cloud: "AzureChina"}}, "https://acct.blob.core.chinacloudapi.cn/c"},
		{config.AzureStorage{Endpoint: "http://127.0.0.1:10000/devstoreaccount1/", Container: "c"}, "http://127.0.0.1:10000/devstoreaccount1/c"},
	}
	for _, c := range cases {
		got, err := ContainerURL(c.cfg)
		if err != nil || got != c.want {
			t.Errorf("ContainerURL(%+v) = %q, %v", c.cfg, got, err)
		}
	}
	if _, err := ContainerURL(config.AzureStorage{Container: "c", Auth: config.AzureAuth{Cloud: "mars"}}); err == nil {
		t.Error("expected error for unknown cloud")
	}
}

func TestMapErr(t *testing.T) {
	cases := map[string]error{
		"BlobNotFound":             storage.ErrNotFound,
		"ContainerNotFound":        storage.ErrNotFound,
		"BlobAlreadyExists":        storage.ErrAlreadyExists,
		"ConditionNotMet":          storage.ErrAlreadyExists,
		"BlobImmutableDueToPolicy": storage.ErrImmutable,
	}
	for code, want := range cases {
		err := mapErr(&azcore.ResponseError{ErrorCode: code, StatusCode: http.StatusConflict})
		if !errors.Is(err, want) {
			t.Errorf("mapErr(%s) = %v", code, err)
		}
	}
	if err := mapErr(&azcore.ResponseError{StatusCode: http.StatusNotFound}); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("bare 404 = %v", err)
	}
}

func TestBlobNameEncoding(t *testing.T) {
	cases := map[string]string{
		"a/b/c.json":      "a/b/c.json",
		"back\\slash":     "back%5Cslash",
		"pct%20":          "pct%2520",
		"trail./dot":      "trail%2E/dot",
		"a/b..":           "a/b%2E%2E",
		"x.y.z":           "x.y.z",
		"colon:star*q?/x": "colon:star*q?/x",
	}
	for in, want := range cases {
		got := EncodeBlobName(in)
		if got != want {
			t.Errorf("EncodeBlobName(%q) = %q, want %q", in, got, want)
		}
		back, err := DecodeBlobName(got)
		if err != nil || back != in {
			t.Errorf("DecodeBlobName(%q) = %q, %v", got, back, err)
		}
	}
	for in, want := range map[string]string{"": "", "a/": "a/", "a/b.": "a/b", "tr./x": "tr%2E/x", "p%": "p%25"} {
		if got := listPrefix(in); got != want {
			t.Errorf("listPrefix(%q) = %q, want %q", in, got, want)
		}
	}
}

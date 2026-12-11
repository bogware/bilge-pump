package bitbucket

import (
	"context"
	"errors"
	"testing"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
)

func TestStub(t *testing.T) {
	ctx := context.Background()
	p, err := provider.New(ctx, config.Source{Name: "bb", Type: Kind}, provider.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if p.Name() != "bb" || p.Kind() != Kind {
		t.Fatalf("unexpected identity %s/%s", p.Name(), p.Kind())
	}
	if len(p.Capabilities().Backup) != 0 {
		t.Fatal("stub must not advertise capabilities")
	}
	if _, err := p.Check(ctx); !errors.Is(err, provider.ErrNotImplemented) {
		t.Fatalf("Check: %v", err)
	}
	if err := p.Discover(ctx, func(model.Unit) error { return nil }); !errors.Is(err, provider.ErrNotImplemented) {
		t.Fatalf("Discover: %v", err)
	}
	if err := p.Export(ctx, model.Unit{}, nil, nil); !errors.Is(err, provider.ErrNotImplemented) {
		t.Fatalf("Export: %v", err)
	}
	if _, err := p.Import(ctx, model.Unit{}, nil, nil, provider.ImportOptions{}); !errors.Is(err, provider.ErrNotImplemented) {
		t.Fatalf("Import: %v", err)
	}
}

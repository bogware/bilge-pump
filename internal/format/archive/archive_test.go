package archive_test

import (
	"testing"

	"github.com/bogware/bilge-pump/internal/format/archive"
	"github.com/bogware/bilge-pump/internal/format/internal/formattest"
)

func TestConformance(t *testing.T) { formattest.Conformance(t, archive.Kind) }

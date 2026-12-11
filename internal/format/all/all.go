// Package all registers every object-storage and replica format implemented
// in this repository. Import it for side effects:
//
//	import _ "github.com/bogware/bilge-pump/internal/format/all"
//
// The kopia format registers from its own package
// (internal/format/kopia) and must be imported separately.
package all

import (
	// Formats register themselves in init.
	_ "github.com/bogware/bilge-pump/internal/format/archive"
	_ "github.com/bogware/bilge-pump/internal/format/bundle"
	_ "github.com/bogware/bilge-pump/internal/format/gitremote"
	_ "github.com/bogware/bilge-pump/internal/format/kopia"
	_ "github.com/bogware/bilge-pump/internal/format/mirror"
)

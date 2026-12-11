// Package all registers every built-in storage backend. Import it for side
// effects.
package all

import (
	// Backends register themselves in init.
	_ "github.com/bogware/bilge-pump/internal/storage/azure"
	_ "github.com/bogware/bilge-pump/internal/storage/filesystem"
	_ "github.com/bogware/bilge-pump/internal/storage/gcs"
	_ "github.com/bogware/bilge-pump/internal/storage/rclone"
	_ "github.com/bogware/bilge-pump/internal/storage/s3"
	_ "github.com/bogware/bilge-pump/internal/storage/sftp"
	_ "github.com/bogware/bilge-pump/internal/storage/webdav"
)

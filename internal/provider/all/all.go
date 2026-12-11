// Package all registers every built-in provider. Import it for side effects.
package all

import (
	// Providers register themselves in init.
	_ "github.com/bogware/bilge-pump/internal/provider/azuredevops"
	_ "github.com/bogware/bilge-pump/internal/provider/bitbucket"
	_ "github.com/bogware/bilge-pump/internal/provider/github"
	_ "github.com/bogware/bilge-pump/internal/provider/gitlab"
	_ "github.com/bogware/bilge-pump/internal/provider/plaingit"
)

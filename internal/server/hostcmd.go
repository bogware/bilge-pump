package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/bogware/bilge-pump/internal/config"
)

// hostCommandSettings returns the settings of cfg that choose programs the
// server runs, or arguments and configuration that can make those programs
// run others, keyed by their path in the document. Empty settings (the
// defaults) are omitted.
func hostCommandSettings(cfg *config.Config) map[string]string {
	out := map[string]string{}
	set := func(path, v string) {
		if v != "" {
			out[path] = v
		}
	}
	list := func(path string, v any, n int) {
		if n > 0 {
			b, _ := json.Marshal(v)
			out[path] = string(b)
		}
	}
	set("git.binary", cfg.Git.Binary)
	set("git.sshCommand", cfg.Git.SSHCommand)
	list("git.extraConfig", cfg.Git.ExtraConfig, len(cfg.Git.ExtraConfig))
	for _, d := range cfg.Destinations {
		r := d.Storage.Rclone
		if r == nil {
			continue
		}
		p := fmt.Sprintf("destinations[%s].storage.rclone.", d.Name)
		set(p+"binary", r.Binary)
		set(p+"configFile", r.ConfigFile)
		list(p+"extraArgs", r.ExtraArgs, len(r.ExtraArgs))
		// A connection string (remote,option=value:path or
		// :backend,option=value:path) can set backend options such as the
		// sftp backend's ssh command, and a leading "-" makes the remote an
		// rclone flag.
		name, _, _ := strings.Cut(strings.TrimPrefix(r.Remote, ":"), ":")
		if strings.Contains(name, ",") || strings.HasPrefix(r.Remote, "-") {
			out[p+"remote"] = r.Remote
		}
	}
	return out
}

// checkHostCommands refuses configuration, submitted through the API or
// console in database mode, that changes which programs the server runs.
// Such settings may only repeat the bootstrap configuration file: changing
// them needs access to the host, not just an admin account.
func (s *Server) checkHostCommands(cfg *config.Config) error {
	boot := hostCommandSettings(s.bootstrap)
	var problems []string
	for path, v := range hostCommandSettings(cfg) {
		if boot[path] != v {
			problems = append(problems, fmt.Sprintf("%s: runs or configures a program on the server host, so it can only be set in the bootstrap configuration file; remove it or use the value from that file", path))
		}
	}
	if len(problems) == 0 {
		return nil
	}
	slices.Sort(problems)
	return &apiError{Status: http.StatusUnprocessableEntity, Code: "invalid_config",
		Message:  "configuration is invalid:\n- " + strings.Join(problems, "\n- "),
		Problems: problems}
}

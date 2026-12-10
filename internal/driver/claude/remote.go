package claude

import (
	"encoding/json"
	"strings"
)

const (
	remoteEnv        = `PATH="$HOME/.local/bin:$PATH"`
	InstallScript    = "curl -fsSL https://claude.ai/install.sh | bash"
	ProbeScript      = `command -v claude >/dev/null 2>&1 || test -x "$HOME/.local/bin/claude"`
	LoginScript      = remoteEnv + " claude auth login"
	AuthStatusScript = remoteEnv + " claude auth status --json"
)

func CallerVars(environ []string) []string {
	var names []string
	for _, entry := range environ {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(name, "ANTHROPIC_") || strings.HasPrefix(name, "CLAUDE") {
			names = append(names, name)
		}
	}
	return names
}

func AttachScript(job string) string {
	return remoteEnv + " exec claude attach " + job
}

func ParseAuth(stdout string) (loggedIn bool, method string, ok bool) {
	var status struct {
		LoggedIn bool   `json:"loggedIn"`
		Method   string `json:"authMethod"`
	}
	start := strings.Index(stdout, "{")
	if start < 0 || json.Unmarshal([]byte(stdout[start:]), &status) != nil {
		return false, "", false
	}
	return status.LoggedIn, status.Method, true
}

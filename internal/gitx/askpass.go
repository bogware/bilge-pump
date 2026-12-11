package gitx

import (
	"fmt"
	"io"
	"os"
	"strings"
)

// Environment variables used to hand credentials to the askpass helper.
// They are set only in the environment of git child processes.
//
//nolint:gosec // environment variable names, not credentials
const (
	envAskpass         = "BILGE_ASKPASS"
	envAskpassUsername = "BILGE_ASKPASS_USERNAME"
	envAskpassPassword = "BILGE_ASKPASS_PASSWORD"
)

// AskpassMain must be called first thing in main(). When the process was
// started by git (or ssh) as an askpass helper it prints the requested
// credential and returns true; the caller should then exit with status 0.
func AskpassMain() bool {
	if os.Getenv(envAskpass) != "1" {
		return false
	}
	prompt := ""
	if len(os.Args) > 1 {
		prompt = os.Args[1]
	}
	answerAskpass(os.Stdout, prompt, os.Getenv(envAskpassUsername), os.Getenv(envAskpassPassword))
	return true
}

// answerAskpass writes the response to an askpass prompt. git asks
// "Username for 'https://host': " and "Password for 'https://user@host': ";
// ssh asks "Enter passphrase for key '...': ". Anything that is not a
// username prompt receives the password.
func answerAskpass(w io.Writer, prompt, username, password string) {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(prompt)), "username") {
		fmt.Fprintln(w, username)
		return
	}
	fmt.Fprintln(w, password)
}

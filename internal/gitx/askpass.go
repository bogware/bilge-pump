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
	envAskpass         = "BILGE_PUMP_ASKPASS"
	envAskpassUsername = "BILGE_PUMP_ASKPASS_USERNAME"
	envAskpassPassword = "BILGE_PUMP_ASKPASS_PASSWORD"
	envAskpassHost     = "BILGE_PUMP_ASKPASS_HOST"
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
	answerAskpass(os.Stdout, prompt, os.Getenv(envAskpassUsername), os.Getenv(envAskpassPassword), os.Getenv(envAskpassHost))
	return true
}

// answerAskpass writes the response to an askpass prompt. git asks
// "Username for 'https://host': " and "Password for 'https://user@host': ";
// ssh asks "Enter passphrase for key '...': ". Anything that is not a
// username prompt receives the password.
//
// A prompt that names a URL is only answered when the URL's host is host,
// the host of the remote the credentials belong to: a redirect, an
// insteadOf rule or an LFS endpoint elsewhere gets an empty answer.
func answerAskpass(w io.Writer, prompt, username, password, host string) {
	if u := promptURL(prompt); u != "" && !sameHost(remoteHost(u), host) {
		fmt.Fprintln(w)
		return
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(prompt)), "username") {
		fmt.Fprintln(w, username)
		return
	}
	fmt.Fprintln(w, password)
}

package secret

import (
	"context"
	"errors"
	"fmt"
	"strings"

	gokeyring "github.com/zalando/go-keyring"
)

// OSKeyringService is the default service name used by the wizard when it
// stores credentials in the OS keychain.
const OSKeyringService = "bilge-pump"

// parseKeyringRef splits "service/account". The account may contain '/'.
func parseKeyringRef(v string) (service, account string, err error) {
	service, account, ok := strings.Cut(v, "/")
	if !ok || service == "" || account == "" {
		return "", "", errors.New(`keyring reference must look like keyring:service/account`)
	}
	return service, account, nil
}

// StoreInOSKeyring saves a secret in the OS keychain (macOS Keychain,
// Windows Credential Manager, Secret Service on Linux) and returns the
// reference to put in configuration.
func StoreInOSKeyring(service, account, value string) (string, error) {
	if service == "" || account == "" {
		return "", errors.New("service and account are required")
	}
	if err := gokeyring.Set(service, account, value); err != nil {
		return "", fmt.Errorf("storing secret in OS keyring: %w", err)
	}
	return "keyring:" + service + "/" + account, nil
}

// DeleteFromOSKeyring removes a secret from the OS keychain.
func DeleteFromOSKeyring(service, account string) error {
	if err := gokeyring.Delete(service, account); err != nil && !errors.Is(err, gokeyring.ErrNotFound) {
		return fmt.Errorf("deleting secret from OS keyring: %w", err)
	}
	return nil
}

func init() {
	Register("keyring", BackendFunc(func(_ context.Context, v string) (string, error) {
		service, account, err := parseKeyringRef(v)
		if err != nil {
			return "", err
		}
		s, err := gokeyring.Get(service, account)
		if errors.Is(err, gokeyring.ErrNotFound) {
			return "", fmt.Errorf("no OS keyring entry for service %q account %q", service, account)
		}
		if err != nil {
			return "", fmt.Errorf("reading OS keyring: %w", err)
		}
		return s, nil
	}))
}

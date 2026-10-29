//go:build darwin

package googlecookies

/*
#cgo LDFLAGS: -framework Security -framework CoreFoundation
#include <Security/Security.h>
#include <stdlib.h>
*/
import "C"

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"unsafe"
)

// runKeychainLookup reads the generic password for an allowlisted browser's
// fixed (service, account) pair from the login keychain via the Security
// framework, in-process. Replaced in tests so unit tests never touch the live
// macOS Keychain.
//
// This is deliberately NOT shelled out to /usr/bin/security: the keychain ACL
// identifies the requesting application, so an in-process read prompts for
// (and "Always Allow" grants access to) the openmessage binary alone. Shelling
// out to `security` would instead add that general-purpose CLI to the item's
// ACL, letting any later `security find-generic-password` call read the key
// with no prompt. ctx is accepted for signature compatibility; the keychain
// call is synchronous and blocks on the GUI prompt, which ctx cannot cancel.
var runKeychainLookup = func(_ context.Context, service, account string) ([]byte, error) {
	cService := C.CString(service)
	defer C.free(unsafe.Pointer(cService))
	cAccount := C.CString(account)
	defer C.free(unsafe.Pointer(cAccount))

	var passwordLen C.UInt32
	var password unsafe.Pointer
	var searchList C.CFTypeRef // typed nil: search the default (login) keychain list

	status := C.SecKeychainFindGenericPassword(
		searchList,
		C.UInt32(len(service)), cService,
		C.UInt32(len(account)), cAccount,
		&passwordLen, &password,
		nil, // no item ref needed
	)
	switch status {
	case C.errSecSuccess:
		// fall through
	case C.errSecItemNotFound:
		return nil, fmt.Errorf("%s key not found in keychain (is the browser installed and run at least once?)", service)
	case C.errSecAuthFailed, C.errSecUserCanceled:
		return nil, fmt.Errorf("keychain access to %s was denied", service)
	default:
		return nil, fmt.Errorf("OSStatus %d", int(status))
	}
	defer C.SecKeychainItemFreeContent(nil, password)

	// C.GoBytes copies into Go-managed memory, so the result stays valid after
	// SecKeychainItemFreeContent releases the C buffer.
	return C.GoBytes(password, C.int(passwordLen)), nil
}

// NativeSupported reports whether this build can refresh cookies without an
// external script: macOS with an allowlisted Chromium browser selected and a
// readable profile present. The first keychain read shows a one-time
// "openmessage wants to access <Browser> Safe Storage" prompt; Always Allow
// persists it, scoped to this binary rather than to /usr/bin/security.
func NativeSupported() bool {
	if _, err := SelectedBrowser(); err != nil {
		return false
	}
	return cookieDBPath(DefaultChromeProfile()) != ""
}

func defaultChromeProfileDir(home string) string {
	if home == "" {
		return ""
	}
	b, err := SelectedBrowser()
	if err != nil || len(b.DarwinProfileParts) == 0 {
		return ""
	}
	parts := append([]string{home}, b.DarwinProfileParts...)
	return filepath.Join(parts...)
}

func resolvePlatformProfileDir(arg, defaultProfile string) string {
	return filepath.Join(filepath.Dir(filepath.Clean(defaultProfile)), arg)
}

func chromeSafeStorageSecrets(ctx context.Context) ([][]byte, error) {
	secret, err := chromeSafeStorageSecret(ctx)
	if err != nil {
		return nil, err
	}
	return [][]byte{secret}, nil
}

// chromeSafeStorageSecret reads the selected Chromium browser's cookie
// encryption password from the login keychain using its fixed allowlisted
// service and account names. The value itself is never logged.
func chromeSafeStorageSecret(ctx context.Context) ([]byte, error) {
	b, err := SelectedBrowser()
	if err != nil {
		return nil, err
	}
	out, err := runKeychainLookup(ctx, b.KeychainService, b.KeychainAccount)
	if err != nil {
		return nil, fmt.Errorf("read %s from keychain: %w", b.KeychainService, err)
	}
	secret := bytes.TrimRight(out, "\n")
	if len(secret) == 0 {
		return nil, fmt.Errorf("%s key was empty", b.KeychainService)
	}
	return secret, nil
}

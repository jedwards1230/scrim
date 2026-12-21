package cli

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// attestorTokenEnv names the attestor credential (#190) in the environment, on
// both sides of it: `scrim hub` accepts it, `scrim mcp --hub` presents it. It is
// the same pairing SCRIM_PUSH_TOKEN already has.
const attestorTokenEnv = "SCRIM_ATTESTOR_TOKEN" //nolint:gosec // G101: env var name, not a hardcoded credential

// attestorTokenFileEnv is the environment fallback for `scrim hub
// --attestor-token-file`.
const attestorTokenFileEnv = "SCRIM_ATTESTOR_TOKEN_FILE" //nolint:gosec // G101: env var name, not a hardcoded credential

// secretFromFileOr resolves a credential that may come from a file or a value
// (a flag or env var): a non-empty file path wins and is read and trimmed, and
// an unreadable or empty file is an error -- an operator who pointed at a file
// meant it, so it never silently falls back. With no file the trimmed value is
// returned, and empty means "not configured". flagName names the file flag in
// errors.
func secretFromFileOr(file, value, flagName string) (string, error) {
	if file == "" {
		return strings.TrimSpace(value), nil
	}
	data, err := os.ReadFile(file) //nolint:gosec // G304: an operator-supplied credential file path, not untrusted input
	if err != nil {
		return "", fmt.Errorf("reading %s: %w", flagName, err)
	}
	secret := strings.TrimSpace(string(data))
	if secret == "" {
		return "", fmt.Errorf("%s %s is empty", flagName, file)
	}
	return secret, nil
}

// resolveMcpAttestor decides whether `scrim mcp` talks to its hub with the
// attestor credential. It returns the attestor ("" when none is configured, in
// which case the push/user-token path in resolveHubTarget applies unchanged),
// any warnings worth a stderr line, and an error for a conflicting setup.
//
//   - The attestor comes from --hub-attestor-file, else SCRIM_ATTESTOR_TOKEN.
//   - It is the hub credential whenever it is set: an ambient SCRIM_PUSH_TOKEN
//     is then ignored, with a warning that the admin token should leave this
//     workload. An explicit --hub-token-file alongside it is a conflict -- the
//     operator asked for two credentials at once.
//   - Without --hub, --hub-attestor-file is a no-op worth a warning (as
//     --hub-token-file is); an ambient env value is silently unused.
func resolveMcpAttestor(hubURL, attestorFile, envAttestor, tokenFile, envPushToken string) (string, []string, error) {
	if hubURL == "" {
		if attestorFile != "" {
			return "", []string{"--hub-attestor-file has no effect without --hub (local mode uses no hub credential)"}, nil
		}
		return "", nil, nil
	}
	attestor, err := secretFromFileOr(attestorFile, envAttestor, "--hub-attestor-file")
	if err != nil || attestor == "" {
		return "", nil, err
	}
	if tokenFile != "" {
		return "", nil, errors.New("--hub-token-file and the attestor (--hub-attestor-file or " + attestorTokenEnv +
			") are mutually exclusive: scrim mcp presents exactly one hub credential")
	}
	var warns []string
	if strings.TrimSpace(envPushToken) != "" {
		warns = append(warns, hubTokenEnv+" is set but ignored: the attestor is this server's hub credential. "+
			"Remove the admin push token from this workload")
	}
	return attestor, warns, nil
}

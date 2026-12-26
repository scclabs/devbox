/*
Copyright 2026 scclabs.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"errors"
	"fmt"
	"io"
	neturl "net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	sshFieldUser       = "user"
	sshFieldHost       = "host"
	sshFieldDevBoxName = "devbox name"
	maxSymlinkHops     = 16
)

type sshTarget struct {
	User         string
	Host         string
	Port         string
	ProxyCommand string
}

// parseSSHEndpoint parses status.endpoints.ssh (for example
// "ssh://demo-default-1234abcd@gw.example.com:2222" or "ssh://gw.example.com")
// into validated user, host, and numeric port components.
func parseSSHEndpoint(raw string) (sshTarget, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return sshTarget{}, errors.New("empty SSH endpoint")
	}
	if !strings.Contains(trimmed, "://") {
		trimmed = "ssh://" + trimmed
	}
	parsed, err := neturl.Parse(trimmed)
	if err != nil {
		return sshTarget{}, fmt.Errorf("parse SSH endpoint %q: %w", raw, err)
	}
	if parsed.Scheme != sshBin {
		return sshTarget{}, fmt.Errorf("unsupported SSH endpoint scheme %q", parsed.Scheme)
	}

	host := parsed.Hostname()
	if err := validateSSHToken(sshFieldHost, host); err != nil {
		return sshTarget{}, err
	}
	port := parsed.Port()
	if port == "" {
		port = "22"
	}
	if err := validatePortString(port); err != nil {
		return sshTarget{}, err
	}
	user := defaultSSHUser
	if parsed.User != nil && parsed.User.Username() != "" {
		user = parsed.User.Username()
	}
	if err := validateSSHToken(sshFieldUser, user); err != nil {
		return sshTarget{}, err
	}
	return sshTarget{User: user, Host: host, Port: port}, nil
}

func parseValidPort(portStr string) (int, bool) {
	if !isAllASCIIDigits(portStr) {
		return 0, false
	}
	p, err := strconv.Atoi(portStr)
	if err != nil || p < 1 || p > 65535 {
		return 0, false
	}
	return p, true
}

func validatePortString(port string) error {
	if _, ok := parseValidPort(port); ok {
		return nil
	}
	return fmt.Errorf("invalid SSH port %q: must be 1-65535", port)
}

// validateSSHToken enforces strict ASCII allowlists per field to prevent
// OpenSSH option injection, token expansion, and ~/.ssh/config directive injection.
func validateSSHToken(field, val string) error {
	if val == "" {
		return fmt.Errorf("SSH %s must not be empty", field)
	}
	if strings.HasPrefix(val, "-") {
		return fmt.Errorf("SSH %s %q must not start with '-'", field, val)
	}
	switch field {
	case flagNamespace:
		return validateDNS1123Label(field, val)
	case sshFieldDevBoxName:
		return validateDNS1123Subdomain(field, val)
	case sshFieldHost, sshFieldUser:
		allow := isAllowedSSHUserChar
		if field == sshFieldHost {
			allow = isAllowedSSHHostChar
		}
		for i := range len(val) {
			if !allow(val[i]) {
				return fmt.Errorf("SSH %s %q contains invalid character", field, val)
			}
		}
		return nil
	default:
		return fmt.Errorf("unsupported SSH field %q", field)
	}
}

func isAllowedSSHUserChar(c byte) bool {
	return (c >= 'a' && c <= 'z') ||
		(c >= 'A' && c <= 'Z') ||
		(c >= '0' && c <= '9') ||
		c == '.' || c == '_' || c == '-'
}

func isAllowedSSHHostChar(c byte) bool {
	return isAllowedSSHUserChar(c) || c == ':'
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func validateDNS1123Label(field, val string) error {
	if len(validation.IsDNS1123Label(val)) > 0 {
		return fmt.Errorf("invalid %s %q: must be a valid DNS-1123 label", field, val)
	}
	return nil
}

func validateDNS1123Subdomain(field, val string) error {
	if len(validation.IsDNS1123Subdomain(val)) > 0 {
		return fmt.Errorf("invalid %s %q: must be a valid DNS-1123 subdomain", field, val)
	}
	return nil
}

func sshHostAlias(namespace, name string) string {
	return "devbox." + namespace + "." + name
}

func sshConfigMarkers(namespace, name string) (string, string) {
	id := namespace + "/" + name
	return "# BEGIN DEVBOX " + id, "# END DEVBOX " + id
}

func validateProxyCommand(cmd string) error {
	for i := range len(cmd) {
		c := cmd[i]
		if c < 0x20 || c == 0x7f {
			return errors.New("SSH ProxyCommand contains control characters")
		}
	}
	return nil
}

func isSafeBareShellChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
		c == '_' || c == '-' || c == '.' || c == '/' || c == ':' || c == '@' || c == '='
}

func shellQuoteArg(arg string) (string, error) {
	if err := validateProxyCommand(arg); err != nil {
		return "", err
	}
	if arg == "" {
		return "''", nil
	}
	bare := true
	for i := range len(arg) {
		if !isSafeBareShellChar(arg[i]) {
			bare = false
			break
		}
	}
	if bare {
		return arg, nil
	}
	return "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'", nil
}

func escapeOpenSSHPercent(s string) string {
	return strings.ReplaceAll(s, "%", "%%")
}

func normalizeProxyKubeconfigPath(raw string) (string, error) {
	p := raw
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			p = filepath.Join(home, rest)
		}
	}
	if !filepath.IsAbs(p) {
		abs, err := filepath.Abs(p)
		if err != nil {
			return "", err
		}
		p = abs
	}
	return p, nil
}

func buildSSHProxyCommand(opts globalOptions, namespace, name string, autoStart bool) (string, error) {
	if err := validateDNS1123Label(flagNamespace, namespace); err != nil {
		return "", err
	}
	if err := validateDNS1123Subdomain(sshFieldDevBoxName, name); err != nil {
		return "", err
	}
	parts := []string{kubectlBin, "devbox", subcmdSSHProxy}
	if opts.kubeconfig != "" {
		if err := validateProxyCommand(opts.kubeconfig); err != nil {
			return "", fmt.Errorf("invalid --kubeconfig for ProxyCommand: %w", err)
		}
		normKC, err := normalizeProxyKubeconfigPath(opts.kubeconfig)
		if err != nil {
			return "", fmt.Errorf("resolve --kubeconfig for ProxyCommand: %w", err)
		}
		q, err := shellQuoteArg(normKC)
		if err != nil {
			return "", fmt.Errorf("invalid --kubeconfig for ProxyCommand: %w", err)
		}
		parts = append(parts, "--kubeconfig", escapeOpenSSHPercent(q))
	}
	if opts.context != "" {
		q, err := shellQuoteArg(opts.context)
		if err != nil {
			return "", fmt.Errorf("invalid --context for ProxyCommand: %w", err)
		}
		parts = append(parts, "--context", escapeOpenSSHPercent(q))
	}
	parts = append(parts, "-n", namespace)
	if autoStart {
		parts = append(parts, "--auto-start")
	}
	parts = append(parts, "--", name)
	return strings.Join(parts, " "), nil
}

func renderSSHConfigBlock(namespace, name string, target sshTarget) (string, error) {
	if err := validateSSHToken(flagNamespace, namespace); err != nil {
		return "", err
	}
	if err := validateSSHToken(sshFieldDevBoxName, name); err != nil {
		return "", err
	}
	if err := validateSSHToken(sshFieldHost, target.Host); err != nil {
		return "", err
	}
	if err := validateSSHToken(sshFieldUser, target.User); err != nil {
		return "", err
	}
	if err := validatePortString(target.Port); err != nil {
		return "", err
	}
	if target.ProxyCommand != "" {
		if err := validateProxyCommand(target.ProxyCommand); err != nil {
			return "", err
		}
	}

	alias := sshHostAlias(namespace, name)
	begin, end := sshConfigMarkers(namespace, name)
	lines := []string{
		begin,
		"Host " + alias,
		"  HostName " + target.Host,
		"  Port " + target.Port,
		"  User " + target.User,
		"  HostKeyAlias " + alias,
	}
	if target.ProxyCommand != "" {
		lines = append(lines, "  ProxyCommand "+target.ProxyCommand)
	}
	lines = append(lines,
		"  ServerAliveInterval 30",
		"  ServerAliveCountMax 3",
		end,
	)
	return strings.Join(lines, "\n"), nil
}

// upsertSSHConfigContent idempotently inserts or replaces the managed block
// delimited by "# BEGIN DEVBOX <ns>/<name>" ... "# END DEVBOX <ns>/<name>".
func upsertSSHConfigContent(existing, namespace, name, block string) (string, error) {
	begin, end := sshConfigMarkers(namespace, name)
	normalized := strings.ReplaceAll(existing, "\r\n", "\n")

	if strings.TrimSpace(normalized) == "" {
		return block + "\n", nil
	}

	trimmed := strings.TrimSuffix(normalized, "\n")
	lines := strings.Split(trimmed, "\n")

	beginIdx := -1
	endIdx := -1
	for i, line := range lines {
		switch strings.TrimSpace(line) {
		case begin:
			if beginIdx != -1 {
				return "", fmt.Errorf("duplicate SSH config marker %q", begin)
			}
			beginIdx = i
		case end:
			if beginIdx == -1 || endIdx != -1 {
				return "", fmt.Errorf("unexpected SSH config marker %q without matching begin marker", end)
			}
			endIdx = i
		}
	}
	if beginIdx != -1 && endIdx == -1 {
		return "", fmt.Errorf("unclosed SSH config marker %q (missing %q)", begin, end)
	}

	blockLines := strings.Split(block, "\n")
	var outLines []string
	if beginIdx != -1 {
		outLines = make([]string, 0, len(lines)-(endIdx-beginIdx+1)+len(blockLines))
		outLines = append(outLines, lines[:beginIdx]...)
		outLines = append(outLines, blockLines...)
		outLines = append(outLines, lines[endIdx+1:]...)
	} else {
		outLines = make([]string, 0, len(lines)+len(blockLines)+1)
		outLines = append(outLines, lines...)
		if len(outLines) > 0 && strings.TrimSpace(outLines[len(outLines)-1]) != "" {
			outLines = append(outLines, "")
		}
		outLines = append(outLines, blockLines...)
	}
	return strings.Join(outLines, "\n") + "\n", nil
}

// resolveSymlinkTarget follows a symlink chain up to maxSymlinkHops so an
// atomic temp-file + rename updates the underlying target instead of replacing
// a symlinked ~/.ssh/config. Dangling relative symlinks are resolved cleanly.
func resolveSymlinkTarget(path string) (string, error) {
	cur := path
	for range maxSymlinkHops {
		info, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return cur, nil
			}
			return "", fmt.Errorf("stat SSH config %s: %w", cur, err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			if !info.Mode().IsRegular() {
				return "", fmt.Errorf("SSH config %s is not a regular file (mode %s)", cur, info.Mode())
			}
			return cur, nil
		}
		linkTarget, err := os.Readlink(cur)
		if err != nil {
			return "", fmt.Errorf("read symlink %s: %w", cur, err)
		}
		if !filepath.IsAbs(linkTarget) {
			baseDir := filepath.Dir(cur)
			if realDir, dirErr := filepath.EvalSymlinks(baseDir); dirErr == nil {
				baseDir = realDir
			}
			linkTarget = filepath.Join(baseDir, linkTarget)
		}
		cur = filepath.Clean(linkTarget)
	}
	info, err := os.Lstat(cur)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cur, nil
		}
		return "", fmt.Errorf("stat SSH config %s: %w", cur, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("too many symlink hops (>%d) resolving %s", maxSymlinkHops, path)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("SSH config %s is not a regular file (mode %s)", cur, info.Mode())
	}
	return cur, nil
}

// readSSHConfigFile reads an existing regular SSH config file without following
// symlinks on Unix (O_NOFOLLOW|O_NONBLOCK) and verifies via fstat that the
// opened descriptor is a regular file before reading.
func readSSHConfigFile(path string) (string, error) {
	f, err := os.OpenFile(path, sshConfigReadFlags, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("open SSH config %s: %w", path, err)
	}
	defer func() {
		_ = f.Close()
	}()

	info, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("stat SSH config %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("SSH config %s is not a regular file (mode %s)", path, info.Mode())
	}

	const maxSSHConfigBytes = 4 << 20
	raw, err := io.ReadAll(io.LimitReader(f, maxSSHConfigBytes+1))
	if err != nil {
		return "", fmt.Errorf("read SSH config %s: %w", path, err)
	}
	if len(raw) > maxSSHConfigBytes {
		return "", fmt.Errorf("SSH config %s exceeds maximum size of %d bytes", path, maxSSHConfigBytes)
	}
	return string(raw), nil
}

func writeSSHConfigFile(cfgPath, namespace, name string, target sshTarget) error {
	block, err := renderSSHConfigBlock(namespace, name, target)
	if err != nil {
		return err
	}

	targetPath, err := resolveSymlinkTarget(cfgPath)
	if err != nil {
		return err
	}

	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create SSH config directory %s: %w", dir, err)
	}

	return withSSHConfigLock(dir, filepath.Base(targetPath), func() error {
		existing, err := readSSHConfigFile(targetPath)
		if err != nil {
			return err
		}

		updated, err := upsertSSHConfigContent(existing, namespace, name, block)
		if err != nil {
			return fmt.Errorf("update SSH config %s: %w", targetPath, err)
		}

		tmp, err := os.CreateTemp(dir, ".devbox-ssh-config-*")
		if err != nil {
			return fmt.Errorf("create temporary SSH config in %s: %w", dir, err)
		}
		tmpPath := tmp.Name()
		cleanup := true
		defer func() {
			if cleanup {
				_ = os.Remove(tmpPath)
			}
		}()

		if err := tmp.Chmod(0o600); err != nil {
			_ = tmp.Close()
			return fmt.Errorf("chmod temporary SSH config: %w", err)
		}
		if _, err := tmp.WriteString(updated); err != nil {
			_ = tmp.Close()
			return fmt.Errorf("write temporary SSH config: %w", err)
		}
		if err := tmp.Close(); err != nil {
			return fmt.Errorf("close temporary SSH config: %w", err)
		}
		if err := os.Rename(tmpPath, targetPath); err != nil {
			return fmt.Errorf("replace SSH config %s: %w", targetPath, err)
		}
		cleanup = false
		return nil
	})
}

// splitSSHExtraArgs separates leading OpenSSH flags (such as -L, -i, -v, or
// bundled forms like -vL 8080:localhost:80 vs -vL8080:localhost:80) from a
// remote command so options are positioned before the user@host destination.
func splitSSHExtraArgs(extra []string) ([]string, []string) {
	var opts []string
	for i := 0; i < len(extra); i++ {
		arg := extra[i]
		if arg == "--" {
			return opts, extra[i+1:]
		}
		if !strings.HasPrefix(arg, "-") || len(arg) < 2 {
			return opts, extra[i:]
		}
		opts = append(opts, arg)
		if sshArgTakesNextValue(arg) && i+1 < len(extra) {
			i++
			opts = append(opts, extra[i])
		}
	}
	return opts, nil
}

// sshArgTakesNextValue scans an OpenSSH short-flag token left-to-right for the
// first option that requires a value. If that option is the final character
// (e.g. "-L", "-vL"), its value is the next argv token; if additional
// characters follow it (e.g. "-vL8080:localhost:80"), they are the value.
func sshArgTakesNextValue(arg string) bool {
	const valueFlags = "BbcDEeFIiJLlmOoPpQRSWw"
	if len(arg) < 2 || arg[0] != '-' || strings.HasPrefix(arg, "--") {
		return false
	}
	for j := 1; j < len(arg); j++ {
		if strings.ContainsRune(valueFlags, rune(arg[j])) {
			return j == len(arg)-1
		}
	}
	return false
}

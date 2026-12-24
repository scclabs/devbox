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

package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"strconv"
	"strings"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	// DefaultAccessScheme is the URL scheme used when --access-scheme is empty.
	DefaultAccessScheme = "https"
	// accessSchemeHTTP switches published endpoints to the plaintext variants.
	accessSchemeHTTP = "http"
	// tcpEndpointPrefix is the URI prefix for published raw TCP access ports.
	tcpEndpointPrefix = "tcp://"
	// maxPublishedSSHUsernameLen is the SSHRoute username limit. Longer
	// names are truncated with a stable hash suffix.
	maxPublishedSSHUsernameLen = 32
	// maxPublishedDNSLabelLen is the DNS label limit for published hosts.
	maxPublishedDNSLabelLen = 63
)

func publishedSchemes(raw string) (httpScheme, grpcScheme string) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case accessSchemeHTTP:
		return accessSchemeHTTP, "grpc"
	default:
		return DefaultAccessScheme, "grpcs"
	}
}

// publishedHost builds a single-label wildcard-TLS-compatible hostname for an
// exposed DevBox port. A deterministic hash over (namespace, devbox, port)
// separated by NUL bytes is always appended so distinct tenants with hyphenated
// names (e.g. alpha/gpu-team vs team-alpha/gpu) can never collide on a shared gateway.
func publishedHost(box *devpilotv1alpha1.DevBox, portName, domain string) string {
	sum := sha256.Sum256([]byte(box.Namespace + "\x00" + box.Name + "\x00" + portName))
	suffix := "-" + hex.EncodeToString(sum[:4])
	base := publishedDNSBase(portName + "-" + box.Name + "-" + box.Namespace)
	maxBase := maxPublishedDNSLabelLen - len(suffix)
	if len(base) > maxBase {
		base = strings.Trim(base[:maxBase], "-")
	}
	if base == "" {
		base = ValueManagedBy
	}
	return base + suffix + "." + domain
}

// publishedURL omits the port when it is the scheme default.
func publishedURL(host string, publicPort int, scheme string) string {
	if publicPort <= 0 || (publicPort == 443 && scheme == DefaultAccessScheme) || (publicPort == 80 && scheme == accessSchemeHTTP) {
		return scheme + "://" + host + "/"
	}
	return fmt.Sprintf("%s://%s:%d/", scheme, host, publicPort)
}

// publishedTCPEndpoint formats a tcp:// URI for a raw TCP access port,
// omitting the port when publicPort is unset or host already carries one.
func publishedTCPEndpoint(host string, publicPort int) string {
	host = strings.TrimSpace(host)
	if host == "" {
		return ""
	}
	if _, _, err := net.SplitHostPort(host); err == nil {
		return tcpEndpointPrefix + host
	}
	bare := strings.Trim(host, "[]")
	if publicPort <= 0 {
		if strings.Contains(bare, ":") {
			return fmt.Sprintf("%s[%s]", tcpEndpointPrefix, bare)
		}
		return tcpEndpointPrefix + bare
	}
	return tcpEndpointPrefix + net.JoinHostPort(bare, strconv.Itoa(publicPort))
}

// publishedSSHEndpoint formats a standard ssh:// URI for the gateway address,
// omitting :22 when the gateway listens on the default SSH port.
func publishedSSHEndpoint(username, addr string) string {
	username = strings.TrimSpace(username)
	addr = strings.TrimSpace(addr)
	if username == "" || addr == "" {
		return ""
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		bare := strings.Trim(addr, "[]")
		if strings.Contains(bare, ":") {
			return fmt.Sprintf("ssh://%s@[%s]", username, bare)
		}
		return fmt.Sprintf("ssh://%s@%s", username, bare)
	}
	if port == "" || port == "22" {
		if strings.Contains(host, ":") {
			return fmt.Sprintf("ssh://%s@[%s]", username, host)
		}
		return fmt.Sprintf("ssh://%s@%s", username, host)
	}
	return fmt.Sprintf("ssh://%s@%s", username, net.JoinHostPort(host, port))
}

// publishedSSHUsername is the gateway login name the operator puts on the
// DevBox's SSHRoute: <devbox>-<namespace>-<hash>, sanitized and bounded, so
// distinct tenants with hyphenated names can never collide on a shared SSHGateway.
func publishedSSHUsername(box *devpilotv1alpha1.DevBox) string {
	sum := sha256.Sum256([]byte(box.Namespace + "\x00" + box.Name))
	suffix := "-" + hex.EncodeToString(sum[:4])
	base := publishedSSHBase(box.Name + "-" + box.Namespace)
	maxBase := maxPublishedSSHUsernameLen - len(suffix)
	if len(base) > maxBase {
		base = strings.TrimRight(base[:maxBase], "-_")
	}
	if base == "" {
		base = ValueManagedBy
	}
	return base + suffix
}

func publishedSSHBase(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(raw) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-_")
	if out == "" {
		return "devbox"
	}
	if first := out[0]; (first < 'a' || first > 'z') && first != '_' {
		out = "devbox-" + out
	}
	return out
}

// publishedDNSBase sanitizes raw into lowercase alphanumerics with invalid runs
// collapsed to a single dash.
func publishedDNSBase(raw string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(raw) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		default:
			if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

// publishedDNSLabel renders a route hostname label: lowercase
// alphanumerics, invalid runs collapsed to one dash, bounded to 63 characters
// with a stable hash suffix.
func publishedDNSLabel(raw string) string {
	label := publishedDNSBase(raw)
	if label == "" {
		return "devbox"
	}
	if len(label) > maxPublishedDNSLabelLen {
		sum := sha256.Sum256([]byte(raw))
		suffix := "-" + hex.EncodeToString(sum[:4])
		label = strings.Trim(label[:maxPublishedDNSLabelLen-len(suffix)], "-") + suffix
	}
	return label
}

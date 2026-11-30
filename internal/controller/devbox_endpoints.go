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
	"strings"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	// DefaultAccessScheme is the URL scheme used when --access-scheme is empty.
	DefaultAccessScheme = "https"
	// accessSchemeHTTP switches published endpoints to the plaintext variants.
	accessSchemeHTTP = "http"
	// maxPublishedSSHUsernameLen mirrors the SSH gateway's route username
	// limit. Longer names are truncated with a stable hash suffix.
	maxPublishedSSHUsernameLen = 32
	// maxPublishedDNSLabelLen is the DNS label limit for published hosts.
	maxPublishedDNSLabelLen = 63
)

// accessEndpointsFor computes status.endpoints from the operator's public
// access configuration. Every field is opt-in: an empty config publishes
// nothing, leaving northbound address synthesis to whichever component owns
// it. This keeps older clusters byte-identical after an upgrade.
func accessEndpointsFor(box *devpilotv1alpha1.DevBox, cfg Config) *devpilotv1alpha1.DevBoxEndpoints {
	if box == nil {
		return nil
	}
	endpoints := &devpilotv1alpha1.DevBoxEndpoints{}
	if sshEnabled(box) {
		if host := strings.TrimSpace(cfg.AccessSSHHost); host != "" {
			endpoints.SSH = publishedSSHUsername(box) + "@" + host
		}
	}
	if ports := publishedPorts(box, cfg); len(ports) > 0 {
		endpoints.Ports = ports
	}
	if endpoints.SSH == "" && len(endpoints.Ports) == 0 {
		return nil
	}
	return endpoints
}

// publishedPorts renders one URL per extra access port. The host format
// matches the northbound gateway convention
// <port>-<devbox>-<namespace>.<domain>.
func publishedPorts(box *devpilotv1alpha1.DevBox, cfg Config) map[string]string {
	domain := strings.Trim(strings.TrimSpace(cfg.AccessDomain), ".")
	if domain == "" || len(box.Spec.Access.Ports) == 0 {
		return nil
	}
	httpScheme, grpcScheme := publishedSchemes(cfg.AccessScheme)
	out := make(map[string]string, len(box.Spec.Access.Ports))
	for _, port := range box.Spec.Access.Ports {
		scheme := httpScheme
		if port.Protocol == ProtocolGRPC {
			scheme = grpcScheme
		}
		out[port.Name] = publishedURL(publishedHost(box, port.Name, domain), cfg.AccessPublicPort, scheme)
	}
	return out
}

func publishedSchemes(raw string) (httpScheme, grpcScheme string) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case accessSchemeHTTP:
		return accessSchemeHTTP, "grpc"
	default:
		return DefaultAccessScheme, "grpcs"
	}
}

func publishedHost(box *devpilotv1alpha1.DevBox, portName, domain string) string {
	return publishedDNSLabel(portName+"-"+box.Name+"-"+box.Namespace) + "." + domain
}

// publishedURL omits the port when it is the scheme default.
func publishedURL(host string, publicPort int, scheme string) string {
	if publicPort <= 0 || (publicPort == 443 && scheme == DefaultAccessScheme) || (publicPort == 80 && scheme == accessSchemeHTTP) {
		return scheme + "://" + host + "/"
	}
	return fmt.Sprintf("%s://%s:%d/", scheme, host, publicPort)
}

// publishedSSHUsername mirrors the SSH gateway route username derived by the
// northbound layer: <namespace>-<devbox>, sanitized and bounded.
func publishedSSHUsername(box *devpilotv1alpha1.DevBox) string {
	base := publishedSSHBase(box.Namespace + "-" + box.Name)
	if len(base) <= maxPublishedSSHUsernameLen {
		return base
	}
	sum := sha256.Sum256([]byte(box.Namespace + "/" + box.Name))
	suffix := "-" + hex.EncodeToString(sum[:4])
	return base[:maxPublishedSSHUsernameLen-len(suffix)] + suffix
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

// publishedDNSLabel mirrors the northbound host label rules: lowercase
// alphanumerics, invalid runs collapsed to one dash, bounded to 63 characters
// with a stable hash suffix.
func publishedDNSLabel(raw string) string {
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
	label := strings.Trim(b.String(), "-")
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

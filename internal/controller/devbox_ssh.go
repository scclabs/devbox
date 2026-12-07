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
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
	"github.com/scclabs/devbox/internal/policy"
	"github.com/scclabs/devbox/internal/sshhost"
)

const (
	// SSHServicePortName is the port name of the Service that fronts a devbox.
	SSHServicePortName = "ssh"
	// SSHSecretSuffix is appended to the DevBox name for the host key secret.
	SSHSecretSuffix = "-hostkey"
	// SSHVolumeName is the pod volume backed by that secret.
	SSHVolumeName = "ssh-hostkey"
	// SSHMountPath must match initroot.SSHDir. It deliberately does not live
	// under InitMountPath: devbox-init keeps that whole prefix out of the
	// merged root, so a key mounted there would vanish after pivot_root.
	SSHMountPath = "/run/devbox-ssh"
	// SSHPort is the port the built-in server listens on.
	SSHPort int32 = 22
)

// Secret data keys. The names are what sshd itself looks for, so an image that
// does ship an sshd can point at the same volume without any translation.
const (
	SSHHostKeyKey      = "ssh_host_ed25519_key"
	SSHHostKeyPubKey   = "ssh_host_ed25519_key.pub"
	SSHAuthorizedKeyID = "authorized_keys"
)

// sshEnabled reports whether the pod should serve SSH. Presence of at least
// one authorized key enables the built-in sshd; empty disables it.
func sshEnabled(box *devpilotv1alpha1.DevBox) bool {
	return box != nil && box.Spec.Access.SSH != nil && len(box.Spec.Access.SSH.AuthorizedKeys) > 0
}

type sshSecretCacheKey struct {
	namespace string
	name      string
	uid       types.UID
}

const (
	maxSSHSecretCacheEntries = 100_000
	sshSecretCreateAttempts  = 3
)

func (r *DevBoxReconciler) sshSecretCache() *boundedLRU[sshSecretCacheKey, [32]byte] {
	r.sshSecretHashesOnce.Do(func() {
		r.sshSecretHashes = newBoundedLRU[sshSecretCacheKey, [32]byte](maxSSHSecretCacheEntries)
	})
	return r.sshSecretHashes
}

func (r *DevBoxReconciler) clearSSHSecretCache(box *devpilotv1alpha1.DevBox) {
	if r == nil || box == nil || box.UID == "" {
		return
	}
	r.sshSecretCache().Delete(sshSecretCacheKey{
		namespace: box.Namespace,
		name:      box.Name + SSHSecretSuffix,
		uid:       box.UID,
	})
}

// ensureSSHSecret creates the host key on first use and keeps authorized_keys
// in step with the spec.
//
// The host key is generated once and never rotated: clients pin it in
// known_hosts, and a new key would greet every user with a host key changed
// warning that they cannot verify.
func (r *DevBoxReconciler) ensureSSHSecret(ctx context.Context, box *devpilotv1alpha1.DevBox) (*corev1.Secret, error) {
	return r.ensureSSHSecretWithPod(ctx, box, nil)
}

func (r *DevBoxReconciler) ensureSSHSecretWithPod(
	ctx context.Context, box *devpilotv1alpha1.DevBox, pod *corev1.Pod,
) (*corev1.Secret, error) {
	log := logf.FromContext(ctx)
	name := box.Name + SSHSecretSuffix

	if box.Spec.Access.SSH != nil {
		for i, key := range box.Spec.Access.SSH.AuthorizedKeys {
			if err := policy.ValidateSSHAuthorizedKey(key); err != nil {
				return nil, fmt.Errorf("access.ssh.authorizedKeys[%d]: %w", i, err)
			}
		}
	}

	gatewayKeys, err := r.gatewayTrustedKeys(ctx)
	if client.IgnoreNotFound(err) != nil {
		return nil, err
	}
	if err != nil {
		// A missing ConfigMap only costs gateway logins; holding the pod back
		// for it would cost the user's direct logins too.
		log.Info("SSH gateway keys not found; rendering user keys only", "configMap", r.Config.SSHGatewayTrustedKeys)
	}
	wanted := authorizedKeysData(box, gatewayKeys)
	wantedHash := sha256.Sum256(wanted)
	cacheKey := sshSecretCacheKey{namespace: box.Namespace, name: name, uid: box.UID}

	// Steady-state fast path: skip uncached Secret GETs when the DevBox pod is
	// already Running at the current generation and authorized_keys (including
	// gateway trusted keys) match the last verified Secret content.
	if pod != nil && box.UID != "" &&
		box.Status.Phase == devpilotv1alpha1.PhaseRunning &&
		box.Status.ObservedGeneration == box.Generation {
		if prevHash, ok := r.sshSecretCache().Get(cacheKey); ok && prevHash == wantedHash {
			return nil, nil
		}
	}

	for attempt := range sshSecretCreateAttempts {
		secret := &corev1.Secret{}
		getErr := r.reader().Get(ctx, client.ObjectKey{Namespace: box.Namespace, Name: name}, secret)
		if isNotFound(getErr) {
			private, public, genErr := sshhost.GenerateHostKey("devpilot:" + box.Name)
			if genErr != nil {
				return nil, fmt.Errorf("generate SSH host key for %s: %w", box.Name, genErr)
			}
			secret = &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      name,
					Namespace: box.Namespace,
					Labels:    map[string]string{LabelManagedBy: ValueManagedBy, LabelDevBoxName: box.Name},
				},
				Type: corev1.SecretTypeOpaque,
				Data: map[string][]byte{
					SSHHostKeyKey:      private,
					SSHHostKeyPubKey:   public,
					SSHAuthorizedKeyID: wanted,
				},
			}
			if ownerErr := ctrlSetOwner(secret, box, r.Scheme); ownerErr != nil {
				return nil, fmt.Errorf("set owner reference on secret %s: %w", name, ownerErr)
			}
			if createErr := r.Create(ctx, secret); createErr != nil {
				if isAlreadyExists(createErr) && attempt+1 < sshSecretCreateAttempts {
					continue
				}
				return nil, fmt.Errorf("create secret %s: %w", name, createErr)
			}
			log.Info("Created SSH host key", "secret", name)
			if box.UID != "" {
				r.sshSecretCache().Set(cacheKey, wantedHash)
			}
			return secret, nil
		}
		if getErr != nil {
			return nil, fmt.Errorf("get secret %s: %w", name, getErr)
		}

		if !isOwnedByDevBox(secret, box) {
			// A tenant that pre-created this name or another DevBox's Secret must
			// not have its key served as this DevBox's platform host key.
			return nil, fmt.Errorf("%w: secret %s already exists and is not managed by devbox %s; delete or rename it to let devbox create the host key",
				errResourceNotOwned, name, box.Name)
		}

		if _, ok := secret.Data[SSHHostKeyKey]; !ok {
			// Overwriting would invalidate every known_hosts entry the user has
			// accumulated. Deleting the secret is the deliberate way to rotate.
			return nil, fmt.Errorf("secret %s has no %s; delete it to regenerate the host key",
				name, SSHHostKeyKey)
		}

		if bytes.Equal(secret.Data[SSHAuthorizedKeyID], wanted) {
			if box.UID != "" {
				r.sshSecretCache().Set(cacheKey, wantedHash)
			}
			return secret, nil
		}
		secret.Data[SSHAuthorizedKeyID] = wanted
		if updateErr := r.Update(ctx, secret); updateErr != nil {
			if isConflict(updateErr) && attempt+1 < sshSecretCreateAttempts {
				continue
			}
			return nil, fmt.Errorf("update authorized keys in secret %s: %w", name, updateErr)
		}
		log.Info("Updated SSH authorized keys", "secret", name)
		if box.UID != "" {
			r.sshSecretCache().Set(cacheKey, wantedHash)
		}
		return secret, nil
	}
	return nil, fmt.Errorf("reconcile secret %s: exhausted retries", name)
}

// authorizedKeysData renders the spec keys, then the SSH gateway's keys, as an
// authorized_keys file: one key per line, newline terminated. A CRD list
// cannot carry a trailing blank line, and sshd rejects a final line without
// one. A key listed twice, say a gateway key an earlier integration copied
// into the spec, is written once.
func authorizedKeysData(box *devpilotv1alpha1.DevBox, gatewayKeys []string) []byte {
	var lines []string
	if box.Spec.Access.SSH != nil {
		lines = append(lines, box.Spec.Access.SSH.AuthorizedKeys...)
	}
	lines = append(lines, gatewayKeys...)
	var out []string
	seen := map[string]struct{}{}
	for _, line := range lines {
		line = strings.TrimSpace(line)
		id := keyIdentity(line)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, line)
	}
	if len(out) == 0 {
		return nil
	}
	return []byte(strings.Join(out, "\n") + "\n")
}

// sshVolume exposes the host key secret to the main container, read-only.
func sshVolume(box *devpilotv1alpha1.DevBox) corev1.Volume {
	return corev1.Volume{
		Name: SSHVolumeName,
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{
				SecretName:  box.Name + SSHSecretSuffix,
				DefaultMode: new(int32(0o400)),
			},
		},
	}
}

// sshCommandFlags tells devbox-init to serve SSH with the mounted key. An
// empty authorized_keys file is still passed: the server fails loudly instead
// of silently starting an endpoint nobody can log in to.
func sshCommandFlags() []string {
	return []string{
		fmt.Sprintf("--ssh-listen=:%d", SSHPort),
		"--ssh-host-key=" + SSHMountPath + "/" + SSHHostKeyKey,
		"--ssh-authorized-keys=" + SSHMountPath + "/" + SSHAuthorizedKeyID,
	}
}

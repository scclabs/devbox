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

package initroot

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/scclabs/devbox/internal/sshhost"
)

func TestBootFailsClosedWhenOverlayNotIntercepted(t *testing.T) {
	started := false
	code, err := Boot(BootOptions{
		Root: DefaultRootDisk,
		VerifyRootFn: func(root string) error {
			return errors.New("overlay-nri did not intercept " + root)
		},
		Starter: func(Command) (Process, error) {
			started = true
			p := newFakeProcess()
			p.exits <- 0
			return p, nil
		},
		SyncFn: func() error { return nil },
	})
	if err == nil || !strings.Contains(err.Error(), "overlay-nri") {
		t.Fatalf("Boot() err = %v, want fail-closed error", err)
	}
	if code != 1 {
		t.Fatalf("Boot() code = %d, want 1", code)
	}
	if started {
		t.Fatal("managed command must not start when fail-closed check fails")
	}
}

func TestBootSupervisesCommandAndSyncs(t *testing.T) {
	syncCalls := 0
	var gotCmd Command
	code, err := Boot(BootOptions{
		Root:         DefaultRootDisk,
		GracePeriod:  time.Second,
		Command:      Command{Path: "/bin/sleep", Args: []string{"10"}},
		VerifyRootFn: func(string) error { return nil },
		Starter: func(cmd Command) (Process, error) {
			gotCmd = cmd
			p := newFakeProcess()
			p.exits <- 0
			return p, nil
		},
		SyncFn: func() error {
			syncCalls++
			return nil
		},
	})
	if err != nil || code != 0 {
		t.Fatalf("Boot() = (%d, %v), want (0, nil)", code, err)
	}
	if gotCmd.Path != "/bin/sleep" || len(gotCmd.Args) != 1 || gotCmd.Args[0] != "10" {
		t.Fatalf("started command = %+v", gotCmd)
	}
	if syncCalls == 0 {
		t.Fatalf("expected SyncFn to run on exit, got %d calls", syncCalls)
	}
}

func TestBootStartsSSHWithoutWrapper(t *testing.T) {
	dir := t.TempDir()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pemBlock, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	hostKey := filepath.Join(dir, "host_key")
	if err := os.WriteFile(hostKey, pem.EncodeToMemory(pemBlock), 0o600); err != nil {
		t.Fatal(err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	authKeys := filepath.Join(dir, "authorized_keys")
	if err := os.WriteFile(authKeys, ssh.MarshalAuthorizedKey(sshPub), 0o600); err != nil {
		t.Fatal(err)
	}

	served := make(chan sshhost.Config, 1)
	code, err := Boot(BootOptions{
		Root:         DefaultRootDisk,
		Command:      Command{Path: "true"},
		VerifyRootFn: func(string) error { return nil },
		Starter: func(Command) (Process, error) {
			p := newFakeProcess()
			go func() {
				// Let startSSH goroutine invoke Serve before Boot exits.
				time.Sleep(20 * time.Millisecond)
				p.exits <- 0
			}()
			return p, nil
		},
		SyncFn: func() error { return nil },
		SSH: &SSHOptions{
			Listen:             "127.0.0.1:0",
			HostKeyPath:        hostKey,
			AuthorizedKeysPath: authKeys,
			Serve: func(ctx context.Context, cfg sshhost.Config) error {
				served <- cfg
				<-ctx.Done()
				return nil
			},
		},
	})
	if err != nil || code != 0 {
		t.Fatalf("Boot() = (%d, %v), want (0, nil)", code, err)
	}
	select {
	case cfg := <-served:
		if len(cfg.Wrapper) != 0 {
			t.Fatalf("SSH Wrapper = %v, want empty (container has no CAP_SYS_ADMIN)", cfg.Wrapper)
		}
	case <-time.After(time.Second):
		t.Fatal("SSH Serve was not called")
	}
}

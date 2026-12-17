//go:build e2e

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

package e2eprocess

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/types"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	nodev1 "k8s.io/api/node/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
	"github.com/scclabs/devbox/internal/metering"
)

const (
	testStorageClass  = "block-nvme"
	testSnapshotClass = "csi-snapclass"
	testManagerNS     = "devbox-system"
	testEnvName       = "envtest"
	testTrueValue     = "true"
	robotUser         = "robot$devbox"
	robotPass         = "e2e-robot-secret"
	meteringToken     = "e2e-metering-bearer-token"
	meteringHMACKey   = "e2e-metering-hmac-secret"
	wakeToken         = "e2e-wake-secret-token"
)

type processHarness struct {
	ctx            context.Context
	cancel         context.CancelFunc
	workDir        string
	projectRoot    string
	managerBin     string
	commitBin      string
	cliBin         string
	kubeconfigPath string

	testEnv   *envtest.Environment
	restCfg   *rest.Config
	k8sClient client.Client
	clientset kubernetes.Interface
	scheme    *runtime.Scheme

	caCertPath     string
	caPool         *x509.CertPool
	robotCredsPath string
	regServer      *faultableRegistry
	meteringServer *faultableMeteringServer
}

var harness *processHarness

func TestE2EProcess(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "DevBox Real-Binary Process & Chaos E2E Suite")
}

func findProjectRoot() string {
	wd, err := os.Getwd()
	Expect(err).NotTo(HaveOccurred())
	cur := wd
	for {
		if _, err := os.Stat(filepath.Join(cur, "go.mod")); err == nil {
			return cur
		}
		parent := filepath.Dir(cur)
		Expect(parent).NotTo(Equal(cur), "could not locate go.mod from %s", wd)
		cur = parent
	}
}

func findEnvTestAssets(projectRoot string) string {
	if envVal := strings.TrimSpace(os.Getenv("KUBEBUILDER_ASSETS")); envVal != "" {
		return envVal
	}
	for _, base := range []string{
		filepath.Join(projectRoot, "bin", "k8s"),
		"/Users/wutz/dev/devbox/bin/k8s",
	} {
		entries, err := os.ReadDir(base)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() {
				return filepath.Join(base, entry.Name())
			}
		}
	}
	return ""
}

func writeKubeconfig(cfg *rest.Config, path string) error {
	kc := clientcmdapi.NewConfig()
	kc.Clusters[testEnvName] = &clientcmdapi.Cluster{
		Server:                   cfg.Host,
		CertificateAuthorityData: cfg.CAData,
	}
	kc.AuthInfos[testEnvName] = &clientcmdapi.AuthInfo{
		ClientCertificateData: cfg.CertData,
		ClientKeyData:         cfg.KeyData,
		Token:                 cfg.BearerToken,
		Username:              cfg.Username,
		Password:              cfg.Password,
	}
	kc.Contexts[testEnvName] = &clientcmdapi.Context{
		Cluster:  testEnvName,
		AuthInfo: testEnvName,
	}
	kc.CurrentContext = testEnvName
	return clientcmd.WriteToFile(*kc, path)
}

func detectPrivateIPv4() net.IP {
	ifaces, err := net.Interfaces()
	Expect(err).NotTo(HaveOccurred())
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			v4 := ipNet.IP.To4()
			if v4 == nil || v4.IsLoopback() || v4.IsLinkLocalUnicast() || !v4.IsPrivate() {
				continue
			}
			return v4
		}
	}
	return net.ParseIP("127.0.0.1")
}

func generateLocalTLS(dir string, extraIP net.IP) (caPath string, tlsCert tls.Certificate, pool *x509.CertPool) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "devbox-e2e-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	Expect(err).NotTo(HaveOccurred())
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caPath = filepath.Join(dir, "ca.crt")
	Expect(os.WriteFile(caPath, caPEM, 0o600)).To(Succeed())

	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	ips := []net.IP{net.ParseIP("127.0.0.1")}
	if extraIP != nil && !extraIP.IsLoopback() {
		ips = append(ips, extraIP)
	}
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: extraIP.String()},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  ips,
		DNSNames:     []string{"localhost"},
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caTmpl, &srvKey.PublicKey, caKey)
	Expect(err).NotTo(HaveOccurred())
	srvPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srvDER})
	srvKeyDER, err := x509.MarshalECPrivateKey(srvKey)
	Expect(err).NotTo(HaveOccurred())
	srvKeyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: srvKeyDER})

	tlsCert, err = tls.X509KeyPair(srvPEM, srvKeyPEM)
	Expect(err).NotTo(HaveOccurred())
	pool = x509.NewCertPool()
	Expect(pool.AppendCertsFromPEM(caPEM)).To(BeTrue())
	return caPath, tlsCert, pool
}

// faultableRegistry runs a real local HTTPS OCI Registry with OCI Distribution v2
// Bearer token exchange, upload status GET range reporting, and injectable mid-upload faults.
type faultableRegistry struct {
	server           *httptest.Server
	host             string
	tokenMu          sync.Mutex
	issuedTokens     map[string]string // token -> scope
	uploadMu         sync.Mutex
	uploadOffsets    map[string]int64
	patchSeen        atomic.Int32
	failPatchCount   atomic.Int32
	dropPatchCount   atomic.Int32
	resumeQueries    atomic.Int32
	stallUploads     atomic.Bool
	tokenIssuedCount atomic.Int32
}

type statusCaptureWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusCaptureWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func newFaultableRegistry(bindIP net.IP, tlsCert tls.Certificate) *faultableRegistry {
	fr := &faultableRegistry{
		issuedTokens:  map[string]string{},
		uploadOffsets: map[string]int64{},
	}
	inner := registry.New()
	mux := http.NewServeMux()
	mux.HandleFunc("/service/token", fr.handleToken)
	mux.HandleFunc("/v2/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/" {
			authz := r.Header.Get("Authorization")
			if !strings.HasPrefix(authz, "Bearer ") {
				w.Header().Set("Docker-Distribution-Api-Version", "registry/2.0")
				w.Header().Set(
					"Www-Authenticate",
					fmt.Sprintf(`Bearer realm="https://%s/service/token",service="e2e-registry"`, r.Host),
				)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Docker-Distribution-Api-Version", "registry/2.0")
			w.WriteHeader(http.StatusOK)
			return
		}

		if fr.stallUploads.Load() && (r.Method == http.MethodPost || r.Method == http.MethodPatch) {
			select {
			case <-r.Context().Done():
			case <-time.After(30 * time.Second):
			}
			return
		}

		if strings.Contains(r.URL.Path, "/blobs/uploads/") {
			switch r.Method {
			case http.MethodGet:
				fr.resumeQueries.Add(1)
				fr.uploadMu.Lock()
				offset := fr.uploadOffsets[r.URL.Path]
				fr.uploadMu.Unlock()
				rng := "0-0"
				if offset > 0 {
					rng = fmt.Sprintf("0-%d", offset-1)
				}
				w.Header().Set("Location", r.URL.Path)
				w.Header().Set("Range", rng)
				w.WriteHeader(http.StatusNoContent)
				return
			case http.MethodPatch:
				// Inject TCP drop on PATCH #2 (chunk 2) and HTTP 500 on PATCH #4 (chunk 3)
				// so resume exercises both fault classes at non-zero offsets.
				seq := fr.patchSeen.Add(1)
				if seq == 2 && fr.dropPatchCount.Add(-1) >= 0 {
					if hj, ok := w.(http.Hijacker); ok {
						if conn, _, err := hj.Hijack(); err == nil {
							_ = conn.Close()
							return
						}
					}
				}
				if seq == 4 && fr.failPatchCount.Add(-1) >= 0 {
					http.Error(w, "injected transient chunk upload error", http.StatusInternalServerError)
					return
				}
				capW := &statusCaptureWriter{ResponseWriter: w, status: http.StatusOK}
				inner.ServeHTTP(capW, r)
				if capW.status == http.StatusAccepted || capW.status == http.StatusNoContent {
					if rng := strings.TrimSpace(capW.Header().Get("Range")); rng != "" {
						if _, endStr, ok := strings.Cut(rng, "-"); ok {
							if endVal, err := strconv.ParseInt(endStr, 10, 64); err == nil && endVal >= 0 {
								fr.uploadMu.Lock()
								fr.uploadOffsets[r.URL.Path] = endVal + 1
								fr.uploadMu.Unlock()
							}
						}
					}
				}
				return
			}
		}

		inner.ServeHTTP(w, r)
	})

	ln, err := net.Listen("tcp", fmt.Sprintf("%s:0", bindIP.String()))
	Expect(err).NotTo(HaveOccurred())
	srv := httptest.NewUnstartedServer(mux)
	srv.Listener = ln
	srv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{tlsCert},
	}
	srv.StartTLS()
	fr.server = srv
	fr.host = strings.TrimPrefix(srv.URL, "https://")
	return fr
}

func (fr *faultableRegistry) handleToken(w http.ResponseWriter, r *http.Request) {
	scopes := r.URL.Query()["scope"]
	needsPush := false
	for _, sc := range scopes {
		if strings.Contains(sc, "push") || strings.Contains(sc, "*") {
			needsPush = true
			break
		}
	}
	u, p, ok := r.BasicAuth()
	if needsPush {
		if !ok || u != robotUser || p != robotPass {
			http.Error(w, "invalid robot credentials", http.StatusUnauthorized)
			return
		}
	} else if ok && (u != robotUser || p != robotPass) {
		http.Error(w, "invalid robot credentials", http.StatusUnauthorized)
		return
	}
	tok := fmt.Sprintf("e2e-jwt-%d", fr.tokenIssuedCount.Add(1))
	fr.tokenMu.Lock()
	fr.issuedTokens[tok] = strings.Join(scopes, " ")
	fr.tokenMu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"token":      tok,
		"expires_in": 300,
	})
}

func (fr *faultableRegistry) close() {
	if fr != nil && fr.server != nil {
		fr.server.Close()
	}
}

func (fr *faultableRegistry) seedBaseImage(repoPath string, caPool *x509.CertPool) (string, string) {
	refStr := fmt.Sprintf("%s/%s:v1", fr.host, repoPath)
	ref, err := name.ParseReference(refStr)
	Expect(err).NotTo(HaveOccurred())

	// Build a minimal valid OCI image with a tiny static layer.
	layer := static.NewLayer([]byte("base-layer-bytes"), types.OCILayer)
	img, err := mutate.AppendLayers(mutate.MediaType(empty.Image, types.OCIManifestSchema1), layer)
	Expect(err).NotTo(HaveOccurred())
	cfgFile, err := img.ConfigFile()
	Expect(err).NotTo(HaveOccurred())
	cfgFile.Architecture = "amd64"
	cfgFile.OS = "linux"
	cfgFile.Config.Cmd = []string{"sleep", "infinity"}
	cfgFile.Config.Env = []string{"PATH=/usr/bin:/bin"}
	img, err = mutate.ConfigFile(img, cfgFile)
	Expect(err).NotTo(HaveOccurred())

	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: caPool, MinVersion: tls.VersionTLS12}}
	auth := &authn.Basic{Username: robotUser, Password: robotPass}
	Expect(remote.Write(ref, img, remote.WithTransport(tr), remote.WithAuth(auth))).To(Succeed())
	digest, err := img.Digest()
	Expect(err).NotTo(HaveOccurred())
	return refStr, digest.String()
}

// faultableMeteringServer collects metering webhook deliveries, validates Bearer + HMAC,
// and supports injecting 503s, slow timeouts, and abrupt TCP disconnects.
type faultableMeteringServer struct {
	server        *httptest.Server
	mu            sync.Mutex
	mode          string // "ok", "503", "timeout", "disconnect"
	received      []metering.Event
	badSignatures int
	badAuth       int
	attempts      atomic.Int32
}

func newFaultableMeteringServer() *faultableMeteringServer {
	ms := &faultableMeteringServer{mode: "ok"}
	ms.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ms.attempts.Add(1)
		ms.mu.Lock()
		mode := ms.mode
		ms.mu.Unlock()

		switch mode {
		case "503":
			http.Error(w, "metering backend unavailable", http.StatusServiceUnavailable)
			return
		case "timeout":
			select {
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
			}
			return
		case "disconnect":
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
					return
				}
			}
			http.Error(w, "disconnect fallback", http.StatusBadGateway)
			return
		}

		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		ms.mu.Lock()
		defer ms.mu.Unlock()

		if r.Header.Get("Authorization") != "Bearer "+meteringToken {
			ms.badAuth++
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mac := hmac.New(sha256.New, []byte(meteringHMACKey))
		_, _ = mac.Write(body)
		wantSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
		if r.Header.Get("X-DevBox-Signature") != wantSig {
			ms.badSignatures++
			http.Error(w, "bad hmac", http.StatusUnauthorized)
			return
		}
		var ev metering.Event
		if err := json.Unmarshal(body, &ev); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		ms.received = append(ms.received, ev)
		w.WriteHeader(http.StatusOK)
	}))
	return ms
}

func (ms *faultableMeteringServer) setMode(mode string) {
	ms.mu.Lock()
	ms.mode = mode
	ms.mu.Unlock()
}

func (ms *faultableMeteringServer) eventsForDevBox(ns, boxName string) []metering.Event {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	var out []metering.Event
	for _, ev := range ms.received {
		if ev.Namespace == ns && ev.DevBoxName == boxName {
			out = append(out, ev)
		}
	}
	return out
}

func (ms *faultableMeteringServer) close() {
	if ms != nil && ms.server != nil {
		ms.server.Close()
	}
}

func freeTCPPort() int {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	Expect(err).NotTo(HaveOccurred())
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

type managedProcess struct {
	cmd        *exec.Cmd
	logs       *bytes.Buffer
	logMu      sync.Mutex
	healthAddr string
	wakeAddr   string
	done       chan error
}

type syncBuffer struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (h *processHarness) startManager(extraArgs ...string) *managedProcess {
	probePort := freeTCPPort()
	wakePort := freeTCPPort()
	healthAddr := fmt.Sprintf("127.0.0.1:%d", probePort)
	wakeAddr := fmt.Sprintf("127.0.0.1:%d", wakePort)

	baseArgs := []string{
		"--kubeconfig=" + h.kubeconfigPath,
		"--health-probe-bind-address=" + healthAddr,
		"--metrics-bind-address=0",
		"--webhook-port=0",
		"--devbox-init-image=" + h.regServer.host + "/public/init:v1",
		"--devbox-commit-image=" + h.regServer.host + "/public/commit:v1",
		"--default-root-disk-storage-class=" + testStorageClass,
		"--registry-default-snapshot-class=" + testStorageClass + "=" + testSnapshotClass,
		"--allowed-internal-registries=" + h.regServer.host,
		"--commit-registry-ca-file=" + h.caCertPath,
		"--commit-push-auth-mode=token-exchange",
		"--commit-system-credentials-file=" + h.robotCredsPath,
		"--commit-allowed-repositories=" + h.regServer.host + "/{namespace}/",
		"--commit-token-exchange-public-prefixes=public/",
		"--wake-bind-address=" + wakeAddr,
		"--wake-auth-token=" + wakeToken,
		// This suite creates throwaway namespaces with random suffixes after the
		// manager has started, so it exercises the explicit cluster-wide scope
		// ("*") that restores the pre-scoping meaning of the legacy token. Scoped
		// and fail-closed credential behaviour is covered by unit tests.
		"--wake-auth-token-namespaces=*",
		"--metering-sink=webhook",
		"--metering-cluster=e2e-process",
		"--metering-webhook-url=" + h.meteringServer.server.URL,
		"--metering-webhook-timeout=1s",
		"--metering-workers=2",
		"--enable-tenant-network-policy=true",
		"--tenant-netpol-skip-namespace-label-keys=netpol.scclabs.dev/external",
		"--target-arch=amd64",
	}
	args := make([]string, 0, len(baseArgs)+len(extraArgs))
	args = append(args, baseArgs...)
	args = append(args, extraArgs...)

	mp := &managedProcess{
		logs:       &bytes.Buffer{},
		healthAddr: healthAddr,
		wakeAddr:   wakeAddr,
		done:       make(chan error),
	}
	w := &syncBuffer{mu: &mp.logMu, buf: mp.logs}
	cmd := exec.Command(h.managerBin, args...)
	cmd.Stdout = w
	cmd.Stderr = w
	cmd.Env = append(
		os.Environ(),
		"ENABLE_WEBHOOKS=false",
		"DEVBOX_NAMESPACE="+testManagerNS,
		"DEVBOX_METERING_WEBHOOK_TOKEN="+meteringToken,
		"DEVBOX_METERING_WEBHOOK_HMAC_SECRET="+meteringHMACKey,
	)
	Expect(cmd.Start()).To(Succeed())
	mp.cmd = cmd

	go func() {
		_ = cmd.Wait()
		close(mp.done)
	}()

	Eventually(func(g Gomega) {
		resp, err := (&http.Client{Timeout: 2 * time.Second}).Get("http://" + healthAddr + "/healthz")
		g.Expect(err).NotTo(HaveOccurred(), "manager logs:\n%s", mp.logString())
		defer func() { _ = resp.Body.Close() }()
		g.Expect(resp.StatusCode).To(Equal(http.StatusOK))
	}, 30*time.Second, 250*time.Millisecond).Should(Succeed())

	return mp
}

func (mp *managedProcess) logString() string {
	mp.logMu.Lock()
	defer mp.logMu.Unlock()
	return mp.logs.String()
}

func (mp *managedProcess) killSIGKILL() {
	if mp == nil || mp.cmd == nil || mp.cmd.Process == nil {
		return
	}
	_ = mp.cmd.Process.Signal(syscall.SIGKILL)
	select {
	case <-mp.done:
	case <-time.After(10 * time.Second):
	}
}

func (mp *managedProcess) stopGraceful() {
	if mp == nil || mp.cmd == nil || mp.cmd.Process == nil {
		return
	}
	_ = mp.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-mp.done:
	case <-time.After(10 * time.Second):
		_ = mp.cmd.Process.Signal(syscall.SIGKILL)
		<-mp.done
	}
}

var _ = BeforeSuite(func() {
	ctx, cancel := context.WithCancel(context.Background())
	projectRoot := findProjectRoot()
	workDir, err := os.MkdirTemp("", "devbox-e2e-proc-*")
	Expect(err).NotTo(HaveOccurred())

	harness = &processHarness{
		ctx:         ctx,
		cancel:      cancel,
		workDir:     workDir,
		projectRoot: projectRoot,
		managerBin:  filepath.Join(workDir, "manager"),
		commitBin:   filepath.Join(workDir, "devbox-commit"),
		cliBin:      filepath.Join(workDir, "kubectl-devbox"),
	}

	By("compiling real manager, devbox-commit, and kubectl-devbox binaries")
	for _, target := range []struct{ pkg, out string }{
		{"./cmd", harness.managerBin},
		{"./cmd/devbox-commit", harness.commitBin},
		{"./cmd/kubectl-devbox", harness.cliBin},
	} {
		cmd := exec.Command("go", "build", "-o", target.out, target.pkg)
		cmd.Dir = projectRoot
		out, buildErr := cmd.CombinedOutput()
		Expect(buildErr).NotTo(HaveOccurred(), "build %s failed: %s", target.pkg, string(out))
	}

	By("generating self-signed TLS CA and launching local HTTPS OCI Registry + Metering Webhook")
	regIP := detectPrivateIPv4()
	caPath, tlsCert, caPool := generateLocalTLS(workDir, regIP)
	harness.caCertPath = caPath
	harness.caPool = caPool
	harness.regServer = newFaultableRegistry(regIP, tlsCert)
	harness.meteringServer = newFaultableMeteringServer()

	// Write robot dockerconfigjson matching the local HTTPS registry.
	authVal := base64.StdEncoding.EncodeToString([]byte(robotUser + ":" + robotPass))
	dockerCfg := map[string]any{
		"auths": map[string]any{
			harness.regServer.host: map[string]string{"auth": authVal},
		},
	}
	rawCfg, err := json.Marshal(dockerCfg)
	Expect(err).NotTo(HaveOccurred())
	harness.robotCredsPath = filepath.Join(workDir, "robot.dockerconfigjson")
	Expect(os.WriteFile(harness.robotCredsPath, rawCfg, 0o600)).To(Succeed())

	By("starting real envtest kube-apiserver + etcd with DevBox and VolumeSnapshot CRDs")
	sch := runtime.NewScheme()
	Expect(clientgoscheme.AddToScheme(sch)).To(Succeed())
	Expect(devpilotv1alpha1.AddToScheme(sch)).To(Succeed())
	Expect(snapshotv1.AddToScheme(sch)).To(Succeed())
	Expect(batchv1.AddToScheme(sch)).To(Succeed())
	Expect(coordinationv1.AddToScheme(sch)).To(Succeed())
	Expect(networkingv1.AddToScheme(sch)).To(Succeed())
	Expect(nodev1.AddToScheme(sch)).To(Succeed())
	Expect(storagev1.AddToScheme(sch)).To(Succeed())
	harness.scheme = sch

	harness.testEnv = &envtest.Environment{
		CRDDirectoryPaths: []string{
			filepath.Join(projectRoot, "config", "crd", "bases"),
			filepath.Join(projectRoot, "internal", "controller", "testdata", "crds"),
		},
		ErrorIfCRDPathMissing: true,
		BinaryAssetsDirectory: findEnvTestAssets(projectRoot),
	}
	harness.restCfg, err = harness.testEnv.Start()
	Expect(err).NotTo(HaveOccurred())

	harness.kubeconfigPath = filepath.Join(workDir, "kubeconfig")
	Expect(writeKubeconfig(harness.restCfg, harness.kubeconfigPath)).To(Succeed())

	harness.k8sClient, err = client.New(harness.restCfg, client.Options{Scheme: sch})
	Expect(err).NotTo(HaveOccurred())
	harness.clientset, err = kubernetes.NewForConfig(harness.restCfg)
	Expect(err).NotTo(HaveOccurred())

	By("seeding devbox-system namespace and block-nvme StorageClass")
	Expect(client.IgnoreAlreadyExists(harness.k8sClient.Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: testManagerNS},
	}))).To(Succeed())

	expand := true
	Expect(client.IgnoreAlreadyExists(harness.k8sClient.Create(ctx, &storagev1.StorageClass{
		ObjectMeta:           metav1.ObjectMeta{Name: testStorageClass},
		Provisioner:          "rbd.csi.ceph.com",
		AllowVolumeExpansion: &expand,
	}))).To(Succeed())
})

var _ = AfterSuite(func() {
	if harness == nil {
		return
	}
	if harness.regServer != nil {
		harness.regServer.close()
	}
	if harness.meteringServer != nil {
		harness.meteringServer.close()
	}
	if harness.cancel != nil {
		harness.cancel()
	}
	if harness.testEnv != nil {
		Expect(harness.testEnv.Stop()).To(Succeed())
	}
	if harness.workDir != "" {
		_ = os.RemoveAll(harness.workDir)
	}
})

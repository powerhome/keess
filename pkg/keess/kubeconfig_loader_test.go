package keess

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"k8s.io/apimachinery/pkg/version"
	"k8s.io/client-go/rest"
)

func newMockLogger() (*zap.SugaredLogger, *observer.ObservedLogs) {
	core, observed := observer.New(zap.DebugLevel)
	logger := zap.New(core).Sugar()
	return logger, observed
}

func newMockWatcher() *fsnotify.Watcher {
	mockWatcher, _ := fsnotify.NewWatcher()
	return mockWatcher
}

func TestKubeconfigLoader_NewKubeconfigLoader(t *testing.T) {
	mockLogger, _ := newMockLogger()
	kcl := NewKubeconfigLoader("/kubeconfig/path", mockLogger, nil, 0, 0)
	assert.NotNil(t, kcl, "KubeconfigLoader should not be nil")
	assert.Equal(t, "/kubeconfig/path", kcl.path, "KubeconfigLoader path should match the provided path")
	assert.NotNil(t, kcl.watcher, "KubeconfigLoader watcher should not be nil")
	assert.Equal(t, mockLogger, kcl.logger, "KubeconfigLoader logger should match the provided logger")
	assert.Empty(t, kcl.remoteKubeClients.clients, "KubeconfigLoader remoteKubeClients should be empty")
	assert.Empty(t, kcl.lastConfigHash, "KubeconfigLoader lastConfigHash should be empty")
	assert.Nil(t, kcl.clientFactory, "KubeconfigLoader clientFactory should be nil")
	assert.Equal(t, 0, kcl.maxRetries, "KubeconfigLoader maxRetries should be 0")
	assert.Equal(t, time.Duration(0), kcl.debounceDuration, "KubeconfigLoader debounceDuration should be 0")
}

func TestKubeconfigLoader_Cleanup(t *testing.T) {
	mockWatcher := newMockWatcher()
	mockLogger, observedLogs := newMockLogger()

	kcl := &KubeconfigLoader{
		watcher: mockWatcher,
		logger:  mockLogger,
	}

	kcl.Cleanup()
	_ = kcl.logger.Sync()
	logs := observedLogs.All()
	if len(logs) != 1 {
		t.Errorf("Expected 1 log entry, got %d", len(logs))
	}
	if logs[0].Message != "Kubeconfig watcher closed" {
		t.Errorf("Expected log message 'Kubeconfig watcher closed', got '%s'", logs[0].Message)
	}
}

func TestKubeconfigLoader_LoadKubeconfig(t *testing.T) {
	testCases := []struct {
		description        string
		kubeConfigPath     string
		remoteKubeClients  map[string]IKubeClient
		expectedLogs       []string
		overrideKCL        *KubeconfigLoader
		shouldHaveContexts bool
		expectedContexts   []string
	}{
		{
			description:    "should error with invalid kubeconfig path",
			kubeConfigPath: "/invalid_path",
			expectedLogs: []string{
				"Failed to check kubeconfig changes: error reading kubeconfig file: open /invalid_path: no such file or directory",
			},
		},
		{
			description:    "should exit with kubeconfig with same hash",
			kubeConfigPath: "./fixtures/kubeconfig_empty.yaml",
			expectedLogs: []string{
				"No changes detected in kubeconfig ./fixtures/kubeconfig_empty.yaml, skipping reload",
			},
			overrideKCL: &KubeconfigLoader{
				lastConfigHash: "fd7ac3e961b70cee118473c502416e803b732b3415aebdf2138c598b61955976",
			},
		},
		{
			description:    "should exit with kubeconfig empty",
			kubeConfigPath: "./fixtures/kubeconfig_empty.yaml",
			expectedLogs: []string{
				"Detected kubeconfig change, reloading: ./fixtures/kubeconfig_empty.yaml",
				"Locked remote clients mutex for cleanup",
				"Unlocked remote clients mutex after cleanup",
				"No contexts found in kubeconfig file: ./fixtures/kubeconfig_empty.yaml",
			},
		},
		{
			description:    "should remove not existing remote client",
			kubeConfigPath: "./fixtures/kubeconfig_empty.yaml",
			expectedLogs: []string{
				"Detected kubeconfig change, reloading: ./fixtures/kubeconfig_empty.yaml",
				"Locked remote clients mutex for cleanup",
				"Removed remote client for cluster: test-cluster",
				"Unlocked remote clients mutex after cleanup",
				"No contexts found in kubeconfig file: ./fixtures/kubeconfig_empty.yaml",
			},
			remoteKubeClients: map[string]IKubeClient{
				"test-cluster": nil,
			},
		},
		{
			description:    "should fail with unreachable remote cluster",
			kubeConfigPath: "./fixtures/kubeconfig_with_test-cluster.yaml",
			expectedLogs: []string{
				"Detected kubeconfig change, reloading: ./fixtures/kubeconfig_with_test-cluster.yaml",
				"Locked remote clients mutex for cleanup",
				"Unlocked remote clients mutex after cleanup",
				"Remote clusters found in kubeconfig: [test-cluster]",
				"Locked remote clients mutex for assignment",
				"Error getting server version for cluster 'test-cluster': Get \"https://127.0.0.1:12345/version?timeout=1s\": dial tcp 127.0.0.1:12345: connect: connection refused",
				"Unlocked remote clients mutex after assignment",
			},
			remoteKubeClients: make(map[string]IKubeClient),
		},
		{
			description:    "should generate kube client from kubeconfig",
			kubeConfigPath: "./fixtures/kubeconfig_with_test-cluster.yaml",
			expectedLogs: []string{
				"Detected kubeconfig change, reloading: ./fixtures/kubeconfig_with_test-cluster.yaml",
				"Locked remote clients mutex for cleanup",
				"Unlocked remote clients mutex after cleanup",
				"Remote clusters found in kubeconfig: [test-cluster]",
				"Locked remote clients mutex for assignment",
				"Connected to remote cluster 'test-cluster' with server version: v1.34.11",
				"Initialized remote cluster client for 'test-cluster'",
				"Remote clusters successfully initialized: [test-cluster]",
				"Unlocked remote clients mutex after assignment",
			},
			remoteKubeClients: make(map[string]IKubeClient),
			overrideKCL: &KubeconfigLoader{
				clientFactory: func(_ *rest.Config) (IKubeClient, error) {
					return &MockKubeClient{}, nil
				},
			},
			shouldHaveContexts: true,
			expectedContexts:   []string{"test-cluster"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			mockLogger, observedLogs := newMockLogger()
			kcl := NewKubeconfigLoader(tc.kubeConfigPath, mockLogger, tc.remoteKubeClients, 0, 0)

			if tc.overrideKCL != nil {
				kcl.lastConfigHash = tc.overrideKCL.lastConfigHash
				kcl.clientFactory = tc.overrideKCL.clientFactory
			}

			kcl.LoadKubeconfig()
			if tc.shouldHaveContexts {
				assert.NotEmpty(t, kcl.remoteKubeClients.clients, "Expected remoteKubeClients.clients to be initialized")
				assert.Equal(t, len(tc.expectedContexts), len(kcl.remoteKubeClients.clients), "Expected remoteKubeClients.clients to match expected contexts")
				for _, context := range tc.expectedContexts {
					_, ok := kcl.remoteKubeClients.clients[context]
					assert.True(t, ok, "Expected remoteKubeClient for context '%s' to be found", context)
				}
			} else {
				assert.Empty(t, kcl.remoteKubeClients.clients, "Expected remoteKubeClients.clients to be empty")
			}

			_ = kcl.logger.Sync()
			logs := observedLogs.All()
			assert.Lenf(t, logs, len(tc.expectedLogs), "Expected %d log entries, got %d", len(tc.expectedLogs), len(logs))
			for i, log := range logs {
				if log.Message != tc.expectedLogs[i] {
					t.Errorf("Expected log message '%s', got '%s'", tc.expectedLogs[i], log.Message)
				}
			}
		})
	}
}

func TestKubeconfigLoader_StartWatching(t *testing.T) {
	testCases := []struct {
		description              string
		kubeConfigPath           string
		remoteKubeClients        map[string]IKubeClient
		timeToWait               int
		createKubeconfig         bool
		expectedLogs             []string
		substituteKubeConfigPath bool
		deleteKubeConfigPath     bool
		recreateKubeConfigPath   bool
		configReloaderMaxRetries int
		expected                 struct {
			lastConfigHash string
		}
	}{
		{
			description:    "should wait for file creation and fail as it reached max retries",
			kubeConfigPath: "./fixtures/non-existent-kubeconfig.yaml",
			timeToWait:     3,
			expectedLogs: []string{
				"Kubeconfig loader goroutine started",
				"Kubeconfig file does not exist yet: ./fixtures/non-existent-kubeconfig.yaml",
				"Error checking kubeconfig file existence: stat ./fixtures/non-existent-kubeconfig.yaml: no such file or directory",
				"Kubeconfig loader goroutine stopped",
			},
			configReloaderMaxRetries: 1,
		},
		{
			description:      "should wait for file creation and then start watching",
			kubeConfigPath:   "./fixtures/non-existent-kubeconfig.yaml",
			timeToWait:       3,
			createKubeconfig: true,
			expectedLogs: []string{ //
				"Kubeconfig loader goroutine started",
				"Kubeconfig file does not exist yet: ./fixtures/non-existent-kubeconfig.yaml",
				"Kubeconfig file does not exist yet: ./fixtures/non-existent-kubeconfig.yaml",
				"Kubeconfig file found, starting watcher: ./fixtures/non-existent-kubeconfig.yaml",
				"Added watcher for kubeconfig file: ./fixtures/non-existent-kubeconfig.yaml",
				"Detected kubeconfig change, reloading: ./fixtures/non-existent-kubeconfig.yaml",
				"Locked remote clients mutex for cleanup",
				"Unlocked remote clients mutex after cleanup",
				"No contexts found in kubeconfig file: ./fixtures/non-existent-kubeconfig.yaml",
			},
			expected: struct {
				lastConfigHash string
			}{
				lastConfigHash: "0078166d266f99e77f5369b52656a2a4ebee2f619aefa560fd0d2afb41a793c7",
			},
			configReloaderMaxRetries: 10,
		},
		{
			description:    "should successfully load kubeconfig, notice it was deleted and then fail as it reached max retries on polling",
			kubeConfigPath: "./fixtures/kubeconfig_empty.yaml",
			timeToWait:     3,
			expectedLogs: []string{
				"Kubeconfig loader goroutine started",
				"Kubeconfig file found, starting watcher: ./fixtures/temp/generated_kubeconfig.yaml",
				"Added watcher for kubeconfig file: ./fixtures/temp/generated_kubeconfig.yaml",
				"Detected kubeconfig change, reloading: ./fixtures/temp/generated_kubeconfig.yaml",
				"Locked remote clients mutex for cleanup",
				"Unlocked remote clients mutex after cleanup",
				"No contexts found in kubeconfig file: ./fixtures/temp/generated_kubeconfig.yaml",
				"Kubeconfig file was removed: ./fixtures/temp/generated_kubeconfig.yaml",
				"Removed watcher for kubeconfig file due to deletion: ./fixtures/temp/generated_kubeconfig.yaml",
				"Kubeconfig loader rewatch goroutine started",
				"Waiting for kubeconfig file to be recreated: ./fixtures/temp/generated_kubeconfig.yaml",
				"Watched kubeconfig file ./fixtures/temp/generated_kubeconfig.yaml was not recreated within the timeout period. Stopping watcher.",
				"Kubeconfig watcher closed",
				"Kubeconfig loader rewatch goroutine stopped",
				"Kubeconfig loader goroutine stopped",
			},
			substituteKubeConfigPath: true,
			deleteKubeConfigPath:     true,
			expected: struct {
				lastConfigHash string
			}{
				lastConfigHash: "fd7ac3e961b70cee118473c502416e803b732b3415aebdf2138c598b61955976",
			},
			configReloaderMaxRetries: 1,
		},
		{
			description:    "should successfully load kubeconfig, notice it was deleted, wait for its recreation and re-add watcher when its recreated",
			kubeConfigPath: "./fixtures/kubeconfig_empty.yaml",
			timeToWait:     3,
			expectedLogs: []string{
				"Kubeconfig loader goroutine started",
				"Kubeconfig file found, starting watcher: ./fixtures/temp/generated_kubeconfig.yaml",
				"Added watcher for kubeconfig file: ./fixtures/temp/generated_kubeconfig.yaml",
				"Detected kubeconfig change, reloading: ./fixtures/temp/generated_kubeconfig.yaml",
				"Locked remote clients mutex for cleanup",
				"Unlocked remote clients mutex after cleanup",
				"No contexts found in kubeconfig file: ./fixtures/temp/generated_kubeconfig.yaml",
				"Kubeconfig file was removed: ./fixtures/temp/generated_kubeconfig.yaml",
				"Removed watcher for kubeconfig file due to deletion: ./fixtures/temp/generated_kubeconfig.yaml",
				"Kubeconfig loader rewatch goroutine started",
				"Waiting for kubeconfig file to be recreated: ./fixtures/temp/generated_kubeconfig.yaml",
				"Kubeconfig file recreated, reloading: ./fixtures/temp/generated_kubeconfig.yaml",
				"Re-added watcher for kubeconfig file: ./fixtures/temp/generated_kubeconfig.yaml",
				"No changes detected in kubeconfig ./fixtures/temp/generated_kubeconfig.yaml, skipping reload",
				"Kubeconfig loader rewatch goroutine stopped",
			},
			substituteKubeConfigPath: true,
			deleteKubeConfigPath:     true,
			recreateKubeConfigPath:   true,
			expected: struct {
				lastConfigHash string
			}{
				lastConfigHash: "fd7ac3e961b70cee118473c502416e803b732b3415aebdf2138c598b61955976",
			},
			configReloaderMaxRetries: 10,
		},
	}

	tempDir := "./fixtures/temp"
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			mockLogger, observedLogs := newMockLogger()
			var dstFile string
			if tc.substituteKubeConfigPath {
				dstFile = tempDir + "/generated_kubeconfig.yaml"
				src, err := os.ReadFile(tc.kubeConfigPath)
				if err != nil {
					t.Fatalf("Failed to read source kubeconfig file: %v", err)
				}
				err = os.WriteFile(dstFile, src, 0644)
				if err != nil {
					t.Fatalf("Failed to write destination kubeconfig file: %v", err)
				}
				t.Cleanup(func() {
					_ = os.Remove(dstFile)
				})
			} else {
				dstFile = tc.kubeConfigPath
			}
			kcl := NewKubeconfigLoader(dstFile, mockLogger, tc.remoteKubeClients, tc.configReloaderMaxRetries, 0)

			ctx, cancel := context.WithCancel(context.Background())
			kcl.StartWatching(ctx)

			if tc.createKubeconfig {
				time.Sleep(time.Duration(2) * time.Second)
				emptyKubeConfig := []byte("apiVersion: v1\nclusters: []\ncontexts: []\n")
				_ = os.WriteFile(tc.kubeConfigPath, emptyKubeConfig, 0644)
				t.Cleanup(func() {
					_ = os.Remove(tc.kubeConfigPath)
				})
			}

			if tc.deleteKubeConfigPath {
				time.Sleep(time.Duration(3) * time.Second)
				_ = os.Remove(dstFile)
			}

			if tc.recreateKubeConfigPath {
				time.Sleep(time.Duration(3) * time.Second)
				src, err := os.ReadFile(tc.kubeConfigPath)
				if err != nil {
					t.Fatalf("Failed to read source kubeconfig file: %v", err)
				}
				err = os.WriteFile(dstFile, src, 0644)
				if err != nil {
					t.Fatalf("Failed to write destination kubeconfig file: %v", err)
				}
			}

			time.Sleep(time.Duration(tc.timeToWait) * time.Second)
			cancel()

			_ = kcl.logger.Sync()
			logs := observedLogs.All()
			assert.Equal(t, tc.expected.lastConfigHash, kcl.lastConfigHash, "Expected lastConfigHash to match expected value")
			assert.Lenf(t, logs, len(tc.expectedLogs), "Expected %d log entries, got %d", len(tc.expectedLogs), len(logs))
			logMessages := make([]string, len(logs))
			for i, log := range logs {
				logMessages[i] = log.Message
			}
			assert.ElementsMatch(t, tc.expectedLogs, logMessages)
		},
		)
	}
}

func TestKubeconfigLoader_RejectsUnsafeContexts(t *testing.T) {
	dir := t.TempDir()
	// Must exist: client-go fails on missing files by itself, which would hide a missing rule.
	existing := filepath.Join(dir, "existing-file")
	assert.NoError(t, os.WriteFile(existing, []byte("x"), 0o600))

	const kubeconfig = `apiVersion: v1
kind: Config
clusters:
- {name: safe, cluster: {server: "https://127.0.0.1:1", certificate-authority-data: Q0E=}}
- {name: ca-path, cluster: {server: "https://127.0.0.1:1", certificate-authority: %[1]s}}
- {name: insecure, cluster: {server: "https://127.0.0.1:1", insecure-skip-tls-verify: true}}
users:
- {name: token, user: {token: t}}
- {name: cert, user: {client-certificate-data: Qw==, client-key-data: Sw==}}
- {name: exec, user: {exec: {apiVersion: client.authentication.k8s.io/v1, interactiveMode: Never, command: %[1]s}}}
- {name: auth-provider, user: {auth-provider: {name: oidc}}}
- {name: token-file, user: {tokenFile: %[1]s}}
- {name: cert-file, user: {client-certificate: %[1]s, client-key-data: Sw==}}
- {name: key-file, user: {client-certificate-data: Qw==, client-key: %[1]s}}
contexts:
- {name: ok-token, context: {cluster: safe, user: token}}
- {name: ok-cert, context: {cluster: safe, user: cert}}
- {name: bad-exec, context: {cluster: safe, user: exec}}
- {name: bad-auth-provider, context: {cluster: safe, user: auth-provider}}
- {name: bad-token-file, context: {cluster: safe, user: token-file}}
- {name: bad-cert-file, context: {cluster: safe, user: cert-file}}
- {name: bad-key-file, context: {cluster: safe, user: key-file}}
- {name: bad-ca-path, context: {cluster: ca-path, user: token}}
- {name: bad-insecure, context: {cluster: insecure, user: token}}
- {name: bad-missing-user, context: {cluster: safe, user: nobody}}
`
	path := filepath.Join(dir, "config")
	assert.NoError(t, os.WriteFile(path, []byte(fmt.Sprintf(kubeconfig, existing)), 0o600))

	mockLogger, _ := newMockLogger()
	kcl := NewKubeconfigLoader(path, mockLogger, map[string]IKubeClient{}, 0, 0)
	var built []string
	kcl.clientFactory = func(c *rest.Config) (IKubeClient, error) {
		// The client is mocked, so check that no unsafe setting reaches it.
		assert.Nil(t, c.ExecProvider)
		assert.Empty(t, c.BearerTokenFile)
		assert.False(t, c.Insecure)
		built = append(built, c.Host)
		return &MockKubeClient{}, nil
	}

	kcl.LoadKubeconfig()

	assert.ElementsMatch(t, []string{"ok-token", "ok-cert"}, slices.Collect(maps.Keys(kcl.remoteKubeClients.clients)))
	assert.Len(t, built, 2)
}

// flakyKubeClient fails ServerVersion while down is true.
type flakyKubeClient struct {
	MockKubeClient
	down *atomic.Bool
}

func (c *flakyKubeClient) ServerVersion() (*version.Info, error) {
	if c.down.Load() {
		return nil, errors.New("unreachable")
	}
	return c.MockKubeClient.ServerVersion()
}

func TestKubeconfigLoader_RetriesUnreachableRemotes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	const flakyContext = "- {name: flaky, context: {cluster: flaky, user: u}}\n"
	const config = `apiVersion: v1
kind: Config
clusters:
- {name: up, cluster: {server: "https://up"}}
- {name: flaky, cluster: {server: "https://flaky"}}
- {name: bad, cluster: {server: "https://bad", insecure-skip-tls-verify: true}}
users:
- {name: u, user: {token: t}}
contexts:
- {name: up, context: {cluster: up, user: u}}
- {name: bad, context: {cluster: bad, user: u}}
` + flakyContext
	assert.NoError(t, os.WriteFile(path, []byte(config), 0o600))

	var up, flaky atomic.Bool
	flaky.Store(true)
	var upBuilds, flakyBuilds atomic.Int32
	logger, logs := newMockLogger()
	kcl := NewKubeconfigLoader(path, logger, map[string]IKubeClient{}, 0, 0)
	kcl.retryInterval = time.Millisecond
	kcl.clientFactory = func(c *rest.Config) (IKubeClient, error) {
		if c.Host == "https://up" {
			upBuilds.Add(1)
			return &flakyKubeClient{down: &up}, nil
		}
		flakyBuilds.Add(1)
		return &flakyKubeClient{down: &flaky}, nil
	}
	connected := func() []string {
		kcl.remoteKubeClients.mutex.Lock()
		defer kcl.remoteKubeClients.mutex.Unlock()
		return slices.Sorted(maps.Keys(kcl.remoteKubeClients.clients))
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	kcl.StartWatching(ctx)

	// Keeps retrying the unreachable remote, and leaves the healthy one alone.
	assert.Eventually(t, func() bool { return flakyBuilds.Load() >= 3 }, 5*time.Second, 5*time.Millisecond)
	assert.Equal(t, []string{"up"}, connected())

	// Connects once it is back, without any change to the file, then stops retrying.
	flaky.Store(false)
	assert.Eventually(t, func() bool { return len(connected()) == 2 }, 5*time.Second, 5*time.Millisecond)
	assert.Equal(t, []string{"flaky", "up"}, connected())
	builds := flakyBuilds.Load()
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, builds, flakyBuilds.Load(), "should stop retrying once connected")
	assert.Equal(t, int32(1), upBuilds.Load(), "should not rebuild the healthy client")

	// A rejected context can't become valid until the file changes, so it is not retried.
	assert.Equal(t, 1, logs.FilterMessageSnippet("Rejected kubeconfig context 'bad'").Len())

	// A remote removed from the kubeconfig is not retried any more.
	flaky.Store(true)
	assert.NoError(t, os.WriteFile(path, []byte(config+"# changed\n"), 0o600))
	assert.Eventually(t, func() bool { return flakyBuilds.Load() >= builds+3 }, 5*time.Second, 5*time.Millisecond)
	upBefore := upBuilds.Load()
	assert.NoError(t, os.WriteFile(path, []byte(strings.Replace(config, flakyContext, "", 1)), 0o600))
	assert.Eventually(t, func() bool { return upBuilds.Load() > upBefore }, 5*time.Second, 5*time.Millisecond)
	builds = flakyBuilds.Load()
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, builds, flakyBuilds.Load(), "should stop retrying a removed remote")
}

func TestKubeconfigLoader_RetryBackoff(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	const config = `apiVersion: v1
kind: Config
clusters:
- {name: down, cluster: {server: "https://down"}}
users:
- {name: u, user: {token: t}}
contexts:
- {name: down, context: {cluster: down, user: u}}
`
	assert.NoError(t, os.WriteFile(path, []byte(config), 0o600))

	var down atomic.Bool
	down.Store(true)
	tries := 0
	logger, _ := newMockLogger()
	kcl := NewKubeconfigLoader(path, logger, map[string]IKubeClient{}, 0, 0)
	defer kcl.Cleanup()
	kcl.clientFactory = func(*rest.Config) (IKubeClient, error) {
		tries++
		return &flakyKubeClient{down: &down}, nil
	}
	// triedOn runs n retry intervals and returns the ones that tried the remote.
	triedOn := func(n int) (ticks []int) {
		for tick := 1; tick <= n; tick++ {
			before := tries
			kcl.retryUnreachable()
			if tries > before {
				ticks = append(ticks, tick)
			}
		}
		return ticks
	}

	kcl.LoadKubeconfig()
	// Waits 1, 2, 4 and 8 intervals, then 10 every time, and never gives up.
	assert.Equal(t, []int{1, 3, 7, 15, 25, 35, 45}, triedOn(50))

	// A changed kubeconfig starts the backoff over.
	assert.NoError(t, os.WriteFile(path, []byte(config+"# changed\n"), 0o600))
	kcl.LoadKubeconfig()
	assert.Equal(t, []int{1, 3, 7}, triedOn(10))
}

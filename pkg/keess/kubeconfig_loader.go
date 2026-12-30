package keess

import (
	"context"
	"crypto/sha256"
	"fmt"
	"keess/pkg/keess/metrics"
	"os"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"go.uber.org/zap"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// Remotes that could not be reached are tried again after 30s, 1m, 2m, 4m, then every 5m.
const (
	remoteRetryInterval = 30 * time.Second
	maxRetryTicks       = 10 // longest wait between tries, in retry intervals
)

type remoteKubeClient struct {
	mutex   *sync.Mutex
	clients map[string]IKubeClient
}

// KubeconfigLoader is a struct that can (re-)load the Kubeconfig from the local filesystem.
type KubeconfigLoader struct {
	path              string
	logger            *zap.SugaredLogger
	watcher           *fsnotify.Watcher
	lastConfigHash    string
	remoteKubeClients remoteKubeClient
	clientFactory     func(config *rest.Config) (IKubeClient, error)
	maxRetries        int
	debounceDuration  time.Duration
	retryInterval     time.Duration
	loadMutex         sync.Mutex           // serializes loads and retries
	kubeConfig        *clientcmdapi.Config // last config loaded, used by retries
	unreachable       []string             // remotes in kubeConfig to try again
	retryBackoff      int                  // current wait between tries, in retry intervals
	retryIn           int                  // retry intervals left until the next try
}

// NewKubeconfigLoader creates a new KubeconfigLoader.
func NewKubeconfigLoader(kubeConfigPath string, logger *zap.SugaredLogger, remoteKubeClients map[string]IKubeClient, configReloaderMaxRetries, configReloaderDebounceTimer int) *KubeconfigLoader {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		metrics.ErrorCount.Inc()
		logger.Error("Error creating fsnotify watcher: ", err)
		return nil
	}
	return &KubeconfigLoader{
		path:              kubeConfigPath,
		logger:            logger,
		watcher:           watcher,
		remoteKubeClients: remoteKubeClient{mutex: &sync.Mutex{}, clients: remoteKubeClients},
		lastConfigHash:    "",
		clientFactory:     nil,
		maxRetries:        configReloaderMaxRetries,
		debounceDuration:  time.Duration(configReloaderDebounceTimer) * time.Millisecond,
		retryInterval:     remoteRetryInterval,
	}
}

// Cleanup closes the watcher and logs an error if it fails.
func (k *KubeconfigLoader) Cleanup() {
	defer k.logger.Info("Kubeconfig watcher closed")
	if err := k.watcher.Close(); err != nil { // fsnotify watcher Linux-backend Close() always returns nil, but we check for errors to be safe
		k.logger.Errorf("Error closing watcher: %s", err)
	}
}

// hasKubeconfigChanged checks if the kubeconfig file has changed by comparing its hash.
func (k *KubeconfigLoader) hasKubeconfigChanged() (bool, string, error) {
	content, err := os.ReadFile(k.path)
	if err != nil {
		return false, "", fmt.Errorf("error reading kubeconfig file: %w", err)
	}

	hash := fmt.Sprintf("%x", sha256.Sum256(content))

	return hash != k.lastConfigHash, hash, nil
}

// LoadKubeconfig loads the kubeconfig from the filesystem and initializes remote clusters.
func (k *KubeconfigLoader) LoadKubeconfig() {
	k.loadMutex.Lock()
	defer k.loadMutex.Unlock()

	changed, currentHash, err := k.hasKubeconfigChanged()
	if err != nil {
		metrics.ErrorCount.Inc()
		k.logger.Errorf("Failed to check kubeconfig changes: %s", err)
		return
	}
	if !changed {
		k.logger.Debugf("No changes detected in kubeconfig %s, skipping reload", k.path)
		return
	}
	k.logger.Debugf("Detected kubeconfig change, reloading: %s", k.path)
	k.remoteKubeClients.mutex.Lock()
	k.logger.Debug("Locked remote clients mutex for cleanup")
	for client := range k.remoteKubeClients.clients { // if we reassign the map, the synchronizers lose the reference to it
		delete(k.remoteKubeClients.clients, client)
		k.logger.Debugf("Removed remote client for cluster: %s", client)
	}
	k.remoteKubeClients.mutex.Unlock()
	k.logger.Debug("Unlocked remote clients mutex after cleanup")

	// Update stored hash
	k.lastConfigHash = currentHash
	k.unreachable = nil
	k.retryBackoff, k.retryIn = 1, 1

	kubeConfig, err := clientcmd.LoadFromFile(k.path)
	if err != nil { // kubeConfig is nil only if the file is empty or invalid
		metrics.ErrorCount.Inc()
		k.logger.Errorf("Error loading kube config from path %s: %s", k.path, err)
		return
	}
	if len(kubeConfig.Contexts) == 0 {
		k.logger.Warnf("No contexts found in kubeconfig file: %s", k.path)
		return
	}

	var remoteClustersName []string
	for contextName := range kubeConfig.Contexts {
		remoteClustersName = append(remoteClustersName, contextName)
	}
	k.logger.Debugf("Remote clusters found in kubeconfig: %v", remoteClustersName)

	k.kubeConfig = kubeConfig
	k.connect(remoteClustersName)
}

// retryUnreachable runs once per retry interval and tries again the remotes that could not
// be reached, waiting longer after each try, up to maxRetryTicks. It uses the config
// already loaded, because the file may be half-written when no change event is pending.
func (k *KubeconfigLoader) retryUnreachable() {
	k.loadMutex.Lock()
	defer k.loadMutex.Unlock()

	if len(k.unreachable) == 0 {
		return
	}
	k.retryIn--
	if k.retryIn > 0 {
		return
	}
	k.retryBackoff = min(k.retryBackoff*2, maxRetryTicks)
	k.retryIn = k.retryBackoff

	k.logger.Debugf("Retrying unreachable remote clusters: %v", k.unreachable)
	remotes := k.unreachable
	k.unreachable = nil
	k.connect(remotes)
}

// connect creates a client for each named context and records the ones that can't be reached.
// Callers must hold loadMutex.
func (k *KubeconfigLoader) connect(remoteClustersName []string) {
	k.remoteKubeClients.mutex.Lock()
	k.logger.Debug("Locked remote clients mutex for assignment")
	var initializedClustersName []string
	for _, cluster := range remoteClustersName {
		if err := validateContext(k.kubeConfig, cluster); err != nil {
			metrics.ErrorCount.Inc()
			metrics.RemoteInitFailed.WithLabelValues(cluster).Set(1)
			k.logger.Errorf("Rejected kubeconfig context '%s': %s", cluster, err)
			continue
		}
		// Build from the validated in-memory config, not the file, which may have changed since.
		remoteClusterConfig, err := clientcmd.NewNonInteractiveClientConfig(*k.kubeConfig, cluster, &clientcmd.ConfigOverrides{}, nil).ClientConfig()
		if err != nil {
			metrics.ErrorCount.Inc()
			k.logger.Errorf("Error building kubeconfig for cluster '%s': %s", cluster, err)
			continue
		}

		remoteClusterConfig.Timeout = 1 * time.Second // Set a timeout for the HTTP client, maybe this should be configurable
		var remoteClusterClient IKubeClient
		if k.clientFactory != nil {
			remoteClusterClient, err = k.clientFactory(remoteClusterConfig)
		} else {
			remoteClusterClient, err = NewKubeClientAdapter(remoteClusterConfig)
		}
		if err != nil {
			metrics.ErrorCount.Inc()
			k.logger.Errorf("Error creating remote clientset for cluster '%s': %s", cluster, err)
			continue
		}
		output, err := remoteClusterClient.ServerVersion()
		// This is a simple way to check if the server is reachable and the config is valid
		if err != nil {
			metrics.ErrorCount.Inc()
			metrics.RemoteInitFailed.WithLabelValues(cluster).Set(1)
			k.logger.Errorf("Error getting server version for cluster '%s': %s", cluster, err)
			k.unreachable = append(k.unreachable, cluster)
			continue
		}
		metrics.RemoteInitFailed.WithLabelValues(cluster).Set(0)
		k.logger.Infof("Connected to remote cluster '%s' with server version: %s", cluster, output.String())

		k.remoteKubeClients.clients[cluster] = remoteClusterClient
		initializedClustersName = append(initializedClustersName, cluster)
		k.logger.Debugf("Initialized remote cluster client for '%s'", cluster)
	}

	if len(initializedClustersName) > 0 {
		k.logger.Infof("Remote clusters successfully initialized: %v", initializedClustersName)
	}

	k.remoteKubeClients.mutex.Unlock()
	k.logger.Debug("Unlocked remote clients mutex after assignment")
}

// StartWatching starts watching the kubeconfig file for changes, including deletions and recreations.
func (k *KubeconfigLoader) StartWatching(ctx context.Context) {
	var debounceTimer *time.Timer // timer to debounce events and avoid multiple reloads
	debounceDuration := k.debounceDuration
	go func() {
		k.logger.Debug("Kubeconfig loader goroutine started")
		metrics.GoroutinesInactive.WithLabelValues("kubeconfig").Dec()
		defer metrics.GoroutinesInactive.WithLabelValues("kubeconfig").Inc()
		defer k.logger.Debug("Kubeconfig loader goroutine stopped")

		_, err := os.Stat(k.path)
		i := 0
		for i < k.maxRetries && err != nil && os.IsNotExist(err) {
			k.logger.Warnf("Kubeconfig file does not exist yet: %s", k.path)
			time.Sleep(2 * time.Second) // Polling interval for file existence
			_, err = os.Stat(k.path)
			if err == nil {
				break
			}
			i++
		}
		if err != nil {
			metrics.ErrorCount.Inc()
			k.logger.Errorf("Error checking kubeconfig file existence: %s", err)
			return
		}
		k.logger.Infof("Kubeconfig file found, starting watcher: %s", k.path)
		if err := k.watcher.Add(k.path); err != nil {
			metrics.ErrorCount.Inc()
			k.logger.Errorf("Error adding watcher for kubeconfig: %s", err)
			return
		}
		k.logger.Debugf("Added watcher for kubeconfig file: %s", k.path)
		k.LoadKubeconfig()

		retryTicker := time.NewTicker(k.retryInterval)
		defer retryTicker.Stop()

		for {
			select {
			case <-retryTicker.C:
				k.retryUnreachable()

			case event, ok := <-k.watcher.Events:
				if !ok {
					return
				}

				if event.Op&(fsnotify.Write|fsnotify.Create) != 0 {
					// Reset debounce timer if another event comes in quickly
					if debounceTimer != nil {
						debounceTimer.Stop()
					}

					debounceTimer = time.AfterFunc(debounceDuration, func() { // this is necessary because "depending on the editor and OS, modifying a file can trigger multiple events": https://github.com/fsnotify/fsnotify/issues/344
						k.logger.Debug("Detected kubeconfig file operation: ", event.Op)
						k.LoadKubeconfig()
					})
				}

				if event.Op&(fsnotify.Remove) != 0 { // TBH, I don't know if this is necessary, but it doesn't hurt
					k.logger.Warnf("Kubeconfig file was removed: %s", k.path)
					_ = k.watcher.Remove(k.path)
					k.logger.Debug("Removed watcher for kubeconfig file due to deletion: ", k.path)

					// Attempt to re-add the watcher when the file is recreated
					go func() {
						k.logger.Debug("Kubeconfig loader rewatch goroutine started")
						defer k.logger.Debug("Kubeconfig loader rewatch goroutine stopped")

						k.logger.Infof("Waiting for kubeconfig file to be recreated: %s", k.path)
						for i := 0; i < k.maxRetries; i++ {
							if _, err := clientcmd.LoadFromFile(k.path); err == nil {
								k.logger.Infof("Kubeconfig file recreated, reloading: %s", k.path)
								if err := k.watcher.Add(k.path); err != nil {
									k.logger.Errorf("Failed to re-add watcher for kubeconfig: %s", err)
								} else {
									k.logger.Debugf("Re-added watcher for kubeconfig file: %s", k.path)
									k.LoadKubeconfig()
								}
								return
							}
							time.Sleep(2 * time.Second) // Polling interval for file recreation
						}
						k.logger.Warnf("Watched kubeconfig file %s was not recreated within the timeout period. Stopping watcher.", k.path)
						k.Cleanup()
					}()
				}

			case <-ctx.Done():
				k.logger.Warn("Kubeconfig watcher stopped by context cancellation.")
				k.Cleanup()

			case err, ok := <-k.watcher.Errors:
				if !ok {
					return
				}
				k.logger.Errorf("Watcher error: %s", err)
			}
		}
	}()
}

// BuildConfigWithContextFromFlags builds a Kubernetes client configuration from the provided context and kubeconfig path.
func BuildConfigWithContextFromFlags(context string, kubeconfigPath string) (*rest.Config, error) {
	return clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: kubeconfigPath},
		&clientcmd.ConfigOverrides{
			CurrentContext: context,
		}).ClientConfig()
}

// validateContext accepts only contexts whose credentials are inline in the kubeconfig.
// Anything that makes client-go run a command, read a local file or skip TLS
// verification is rejected before a client is built.
func validateContext(config *clientcmdapi.Config, name string) error {
	ctx := config.Contexts[name]
	user, ok := config.AuthInfos[ctx.AuthInfo]
	if !ok {
		return fmt.Errorf("user %q not found", ctx.AuthInfo)
	}
	cluster, ok := config.Clusters[ctx.Cluster]
	if !ok {
		return fmt.Errorf("cluster %q not found", ctx.Cluster)
	}

	switch {
	case user.Exec != nil:
		return fmt.Errorf("user %q: exec is not allowed", ctx.AuthInfo)
	case user.AuthProvider != nil:
		return fmt.Errorf("user %q: auth-provider is not allowed", ctx.AuthInfo)
	case user.TokenFile != "", user.ClientCertificate != "", user.ClientKey != "":
		return fmt.Errorf("user %q: file paths are not allowed, use inline data", ctx.AuthInfo)
	case cluster.CertificateAuthority != "":
		return fmt.Errorf("cluster %q: certificate-authority path is not allowed, use certificate-authority-data", ctx.Cluster)
	case cluster.InsecureSkipTLSVerify:
		return fmt.Errorf("cluster %q: insecure-skip-tls-verify is not allowed", ctx.Cluster)
	}
	return nil
}

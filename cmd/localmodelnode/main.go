/*
Copyright 2024 The KServe Authors.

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
	"context"
	"flag"
	"fmt"
	"os"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/kubernetes"
	_ "k8s.io/client-go/plugin/pkg/client/auth/gcp"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/manager/signals"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	localmodelnodecontroller "github.com/talt5/localmodelcache/pkg/controller/v1alpha1/localmodelnode"
	"github.com/talt5/localmodelcache/pkg/localmodelcache"
	"github.com/talt5/localmodelcache/pkg/logging"
	lmcmetrics "github.com/talt5/localmodelcache/pkg/metrics"
	"github.com/talt5/localmodelcache/pkg/oteljson"
	lmcscheme "github.com/talt5/localmodelcache/pkg/scheme"
)

var setupLog = ctrl.Log.WithName("setup")

const (
	LeaderLockName = "localmodelcache-node-manager-leader-lock"
)

// Options defines the program configurable options that may be passed on the command line.
type Options struct {
	metricsAddr          string
	enableLeaderElection bool
	probeAddr            string
	metricsSecure        bool
	metricsCertPath      string
	tlsMinVersion        string
	tlsCipherSuites      string
	zapOpts              zap.Options
	logFormat            oteljson.Format
}

// DefaultOptions returns the default values for the program options.
func DefaultOptions() Options {
	return Options{
		metricsAddr:          ":8080",
		enableLeaderElection: false,
		probeAddr:            ":8081",
		zapOpts:              zap.Options{},
		logFormat:            oteljson.FormatZap,
	}
}

// GetOptions parses the program flags and returns them as Options.
func GetOptions() Options {
	opts := DefaultOptions()
	flag.StringVar(&opts.metricsAddr, "metrics-addr", opts.metricsAddr, "The address the metric endpoint binds to.")
	flag.BoolVar(&opts.enableLeaderElection, "leader-elect", opts.enableLeaderElection,
		"Enable leader election for localmodelcache controller manager. "+
			"Enabling this will ensure there is only one active localmodelcache controller manager.")
	flag.BoolVar(&opts.metricsSecure, "metrics-secure", opts.metricsSecure, "Serve metrics over HTTPS with Kubernetes authentication and authorization.")
	flag.StringVar(&opts.metricsCertPath, "metrics-cert-path", opts.metricsCertPath, "Directory containing tls.crt and tls.key for the metrics server. If empty, self-signed certificates are generated.")
	flag.StringVar(&opts.tlsMinVersion, "tls-min-version", opts.tlsMinVersion, "Minimum TLS version (VersionTLS12, VersionTLS13). Defaults to VersionTLS12.")
	flag.StringVar(&opts.tlsCipherSuites, "tls-cipher-suites", opts.tlsCipherSuites, "Comma-separated list of TLS cipher suites (Go names). If empty, Go defaults are used.")
	opts.zapOpts.BindFlags(flag.CommandLine)
	oteljson.BindFlags(flag.CommandLine, &opts.logFormat)
	flag.Parse()
	return opts
}

func main() {
	// The download Jobs run the same image to check their disk.
	if len(os.Args) == 4 && os.Args[1] == localmodelnodecontroller.CheckDiskCommand {
		os.Exit(localmodelnodecontroller.CheckDisk(os.Args[2], os.Args[3], os.Stdout))
	}
	options := GetOptions()
	if options.logFormat == oteljson.FormatOTelJSON {
		oteljson.Apply(&options.zapOpts, "localmodelcache-node-controller", os.Stdout)
	}
	ctrl.SetLogger(logging.Quiet(zap.New(zap.UseFlagOptions(&options.zapOpts))))

	// Get a config to talk to the apiserver
	setupLog.Info("Setting up client for manager")
	cfg, err := config.GetConfig()
	if err != nil {
		setupLog.Error(err, "unable to set up client config")
		os.Exit(1)
	}

	// Setup clientset to directly talk to the api server
	clientSet, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		setupLog.Error(err, "unable to create clientSet")
		os.Exit(1)
	}

	tlsOpts, err := resolveTLS(context.Background(), options.tlsMinVersion, options.tlsCipherSuites)
	if err != nil {
		setupLog.Error(err, "unable to resolve TLS configuration")
		os.Exit(1)
	}

	// Create a new Cmd to provide shared dependencies and start components
	setupLog.Info("Setting up manager")
	metricsServerOptions, err := lmcmetrics.ConfigureServerOptions(metricsserver.Options{
		BindAddress:   options.metricsAddr,
		SecureServing: options.metricsSecure,
		CertDir:       options.metricsCertPath,
		TLSOpts:       tlsOpts,
	})
	if err != nil {
		setupLog.Error(err, "unable to configure metrics server")
		os.Exit(1)
	}

	jobNamespace, err := downloadJobNamespace(context.Background(), clientSet)
	if err != nil {
		setupLog.Error(err, "unable to read the job namespace")
		os.Exit(1)
	}

	nodeName := os.Getenv("NODE_NAME")
	if nodeName == "" {
		setupLog.Error(nil, "NODE_NAME is not set")
		os.Exit(1)
	}

	mgr, err := manager.New(cfg, manager.Options{
		Cache: cache.Options{
			DefaultTransform: cache.TransformStripManagedFields(),
			ByObject: map[client.Object]cache.ByObject{
				// The agent may only read Jobs in this namespace.
				&batchv1.Job{}: {Namespaces: map[string]cache.Config{jobNamespace: {}}},
				// Only the Pods of this node, which tell which models are in use on it.
				&corev1.Pod{}: {
					Field:     fields.OneTermEqualSelector("spec.nodeName", nodeName),
					Transform: localmodelnodecontroller.StripPod,
				},
			},
		},
		Metrics:                metricsServerOptions,
		LeaderElection:         options.enableLeaderElection,
		LeaderElectionID:       LeaderLockName,
		HealthProbeBindAddress: options.probeAddr,
	})
	if err != nil {
		setupLog.Error(err, "unable to set up overall controller manager")
		os.Exit(1)
	}

	setupLog.Info("Registering Components.")

	setupLog.Info("Setting up controller schemes")
	if err := lmcscheme.AddControllerAPIs(mgr.GetScheme()); err != nil {
		setupLog.Error(err, "unable to add controller APIs to scheme")
		os.Exit(1)
	}

	// Setup LocalModelNode controller
	setupLog.Info("Setting up v1alpha1 LocalModelNode controller")
	stopCtx, stop := context.WithCancel(signals.SetupSignalHandler())
	reconciler := &localmodelnodecontroller.LocalModelNodeReconciler{
		Client:       mgr.GetClient(),
		APIReader:    mgr.GetAPIReader(),
		JobNamespace: jobNamespace,
		Clientset:    clientSet,
		Log:          ctrl.Log.WithName("v1alpha1Controllers").WithName("LocalModelNode"),
		Scheme:       mgr.GetScheme(),
		Recorder:     mgr.GetEventRecorder("localmodelcache-node-agent"),
		Restart:      stop,
	}

	if err = reconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "v1alpha1Controllers", "LocalModelNode")
		os.Exit(1)
	}

	// Start the Cmd
	setupLog.Info("Starting the Cmd.")
	startCtx, err := setupDistroStartup(stopCtx, mgr)
	if err != nil {
		setupLog.Error(err, "Failed to set up distro startup; profile changes will not trigger a restart")
	}
	if err := mgr.Start(startCtx); err != nil {
		setupLog.Error(err, "unable to run the manager")
		os.Exit(1)
	}
}

// downloadJobNamespace reads the namespace of the download Jobs from the settings.
func downloadJobNamespace(ctx context.Context, clientset kubernetes.Interface) (string, error) {
	configMap, err := localmodelcache.GetConfigMap(ctx, clientset)
	if err != nil {
		return "", err
	}
	config, err := localmodelcache.NewLocalModelConfig(configMap)
	if err != nil {
		return "", err
	}
	if config.JobNamespace == "" {
		return "", fmt.Errorf("localModel.jobNamespace is not set in ConfigMap %s/%s", configMap.Namespace, configMap.Name)
	}
	return config.JobNamespace, nil
}

// SPDX-License-Identifier: AGPL-3.0-only

package cmd

import (
	"flag"
	"fmt"
	"os"

	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	"go.miloapis.com/instrumentation/buildinfo"
	"go.miloapis.com/instrumentation/logging"

	netboxv1alpha1 "go.miloapis.com/netbox-provider/api/v1alpha1"
	"go.miloapis.com/netbox-provider/internal/config"
	"go.miloapis.com/netbox-provider/internal/controller"
	"go.miloapis.com/netbox-provider/internal/fleet"
	"go.miloapis.com/netbox-provider/internal/netbox"
)

var (
	scheme = runtime.NewScheme()
	codecs = serializer.NewCodecFactory(scheme, serializer.EnableStrict)
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(config.AddToScheme(scheme))
	utilruntime.Must(config.RegisterDefaults(scheme))
	utilruntime.Must(netboxv1alpha1.AddToScheme(scheme))
}

func newOperatorCommand(info BuildInfo) *cobra.Command {
	var (
		leaderElectionNamespace string
		watchNamespace          string
		probeAddr               string
		serverConfigFile        string
	)

	opts := zap.Options{}

	cmd := &cobra.Command{
		Use:   "operator",
		Short: "Run the netbox-provider operator (controller-runtime manager)",
		RunE: func(cmd *cobra.Command, args []string) error {
			buildinfo.SetVersion(info.Version)
			ctrl.SetLogger(logging.New(&opts))

			setupLog := ctrl.Log.WithName("setup")
			setupLog.Info("starting netbox-provider operator",
				"version", info.Version,
				"gitCommit", info.GitCommit,
				"gitTreeState", info.GitTreeState,
				"buildDate", info.BuildDate,
			)

			var serverConfig config.NetBoxSourceOperator
			var configData []byte
			if len(serverConfigFile) > 0 {
				var err error
				configData, err = os.ReadFile(serverConfigFile)
				if err != nil {
					return fmt.Errorf("reading server config from %q: %w", serverConfigFile, err)
				}
			}

			if err := runtime.DecodeInto(codecs.UniversalDecoder(), configData, &serverConfig); err != nil {
				return fmt.Errorf("decoding server config: %w", err)
			}

			setupLog.Info("server config loaded", "kubeconfigPath", serverConfig.KubeconfigPath,
				"fleetKubeconfigPath", serverConfig.Fleet.KubeconfigPath)

			cfg, err := serverConfig.RestConfig()
			if err != nil {
				return fmt.Errorf("loading rest config: %w", err)
			}

			ctx := ctrl.SetupSignalHandler()

			bootstrapClient, err := client.New(cfg, client.Options{Scheme: scheme})
			if err != nil {
				return fmt.Errorf("creating bootstrap client: %w", err)
			}

			metricsServerOptions := serverConfig.MetricsServer.Options(ctx, bootstrapClient)

			var webhookServer webhook.Server
			if serverConfig.WebhookServer != nil {
				webhookServer = webhook.NewServer(
					serverConfig.WebhookServer.Options(ctx, bootstrapClient),
				)
			} else {
				setupLog.Info("webhookServer not configured; admission webhook server disabled")
			}

			// NetBoxSources, NetBoxMappings and token Secrets are read and
			// watched only in the watched namespace, so the service account
			// needs no cluster-wide role (see config/README.md). Secrets are
			// cached as metadata only.
			mgr, err := ctrl.NewManager(cfg, ctrl.Options{
				Scheme:                  scheme,
				Cache:                   controller.CacheOptions(watchNamespace),
				Metrics:                 metricsServerOptions,
				WebhookServer:           webhookServer,
				HealthProbeBindAddress:  probeAddr,
				LeaderElection:          leaderElectionNamespace != "",
				LeaderElectionID:        "netbox-provider-manager.netbox.miloapis.com",
				LeaderElectionNamespace: leaderElectionNamespace,
			})
			if err != nil {
				return fmt.Errorf("starting manager: %w", err)
			}

			// Fleet records are read and created through an uncached client so
			// every plan is made against current state, never a stale cache.
			fleetCfg, err := serverConfig.FleetRestConfig()
			if err != nil {
				return fmt.Errorf("loading Fleet rest config: %w", err)
			}
			fleetClient, err := client.New(fleetCfg, client.Options{})
			if err != nil {
				return fmt.Errorf("creating Fleet client: %w", err)
			}

			// Every source in Create mode reads the served DeviceClaim schema
			// before it writes, whatever the physical schema mode.
			claimSchema, err := fleet.NewProjectSchema(fleetCfg)
			if err != nil {
				return fmt.Errorf("reading the project OpenAPI of Fleet: %w", err)
			}
			var projectSchema *fleet.ProjectSchema
			switch serverConfig.Fleet.PhysicalFleetSchemaMode {
			case fleet.ProjectOpenAPIV3:
				if serverConfig.Fleet.KubeconfigPath == "" {
					return fmt.Errorf("explicit Fleet kubeconfig required for project OpenAPI")
				}
				projectSchema, err = fleet.NewProjectSchema(fleetCfg)
				if err != nil {
					return err
				}
			case "", "CRD":
			default:
				return fmt.Errorf("unsupported physical Fleet schema mode")
			}
			shared, err := sharedWrite(serverConfig.Fleet, leaderElectionNamespace, watchNamespace, projectSchema != nil)
			if err != nil {
				return err
			}
			if err = (&controller.NetBoxSourceReconciler{
				SharedWrite:             shared,
				PhysicalFleetSchemaMode: serverConfig.Fleet.PhysicalFleetSchemaMode, ProjectSchema: projectSchema,
				ClaimSchema:       claimSchema,
				Client:            mgr.GetClient(),
				APIReader:         mgr.GetAPIReader(),
				Fleet:             fleetClient,
				Recorder:          mgr.GetEventRecorder("netbox-provider"),
				PhysicalSourceID:  serverConfig.Fleet.PhysicalSourceID,
				PhysicalSourceURL: serverConfig.Fleet.PhysicalSourceURL, PhysicalSiteID: serverConfig.Fleet.PhysicalSiteID, PhysicalTargetNamespace: serverConfig.Fleet.PhysicalTargetNamespace,
				PhysicalSchemaSHA256:      serverConfig.Fleet.PhysicalSchemaSHA256,
				PhysicalFleetSchemaSHA256: serverConfig.Fleet.PhysicalFleetSchemaSHA256,
			}).SetupWithManager(mgr); err != nil {
				return fmt.Errorf("creating NetBoxSource controller: %w", err)
			}

			if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
				return fmt.Errorf("setting up health check: %w", err)
			}
			if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
				return fmt.Errorf("setting up ready check: %w", err)
			}

			setupLog.Info("starting manager")
			if err := mgr.Start(ctx); err != nil {
				return fmt.Errorf("running manager: %w", err)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	cmd.Flags().StringVar(&leaderElectionNamespace, "leader-election-namespace", "",
		"Namespace of the leader-election lease. Setting it enables leader election, so only one replica reconciles.")
	cmd.Flags().StringVar(&watchNamespace, "namespace", "",
		"Only namespace whose NetBoxSources, NetBoxMappings and token Secrets are read and watched. Empty reads every namespace, watches the metadata of every Secret, and needs cluster-wide access.")
	cmd.Flags().StringVar(&serverConfigFile, "config", "", "Path to the operator config file.")

	// zap.Options.BindFlags accepts *flag.FlagSet (stdlib). Bridge via pflag's
	// AddGoFlagSet so the zap flags are surfaced on the cobra command.
	zapFlags := flag.NewFlagSet("zap", flag.ContinueOnError)
	opts.BindFlags(zapFlags)
	cmd.Flags().AddGoFlagSet(zapFlags)

	return cmd
}

// sharedWrite returns the shared physical write authority the configuration
// pins, or nil when it pins none. A profile the manager could never satisfy
// is an error, so the process fails at startup instead of holding its source
// on every reconcile.
func sharedWrite(fleetConfig config.FleetConfig, leaderElectionNamespace, watchNamespace string, projectOpenAPI bool) (*controller.SharedWrite, error) {
	profile := fleetConfig.SharedPhysicalWrite
	if profile == nil {
		return nil, nil
	}
	if leaderElectionNamespace == "" || watchNamespace == "" || profile.Namespace != watchNamespace || !projectOpenAPI || fleetConfig.PhysicalSourceID != "" || profile.Name == "" || profile.SourceID == "" {
		return nil, fmt.Errorf("sharedPhysicalWrite requires the watched source, existing leader election, project OpenAPI and no single-site profile")
	}
	if !netbox.ValidPinnedSites(profile.Sites) {
		return nil, fmt.Errorf("sharedPhysicalWrite sites must list 1 to %d positive site IDs, each once", netbox.MaxPinnedSites)
	}
	return &controller.SharedWrite{ObservePins: controller.ObservePins{Source: client.ObjectKey{Namespace: profile.Namespace, Name: profile.Name}, UID: profile.UID, System: profile.SourceID, URL: profile.URL, Target: profile.Target, Sites: profile.Sites, Revision: profile.MappingRevision, Schema: fleetConfig.PhysicalSchemaSHA256}, Generation: profile.Generation, MappingRV: profile.MappingResourceVersion}, nil
}

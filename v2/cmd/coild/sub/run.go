package sub

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"github.com/go-logr/zapr"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	v2 "github.com/cybozu-go/coil/v2"
	coilv2 "github.com/cybozu-go/coil/v2/api/v2"
	"github.com/cybozu-go/coil/v2/controllers"
	"github.com/cybozu-go/coil/v2/pkg/constants"
	"github.com/cybozu-go/coil/v2/pkg/indexing"
	"github.com/cybozu-go/coil/v2/pkg/ipam"
	"github.com/cybozu-go/coil/v2/pkg/nat/netfilter"
	"github.com/cybozu-go/coil/v2/pkg/nodenet"
	"github.com/cybozu-go/coil/v2/runners"
)

const (
	gracefulTimeout = 20 * time.Second
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(coilv2.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

func subMain() error {
	// coild needs a raw zap logger for grpc_zip.
	zapLogger := zap.NewRaw(zap.UseFlagOptions(&cfg.ZapOpts))
	defer func() {
		_ = zapLogger.Sync()
	}()

	grpcLogger := zapLogger.Named("grpc")
	ctrl.SetLogger(zapr.NewLogger(zapLogger))

	nodeName := os.Getenv(constants.EnvNode)
	if nodeName == "" {
		return errors.New(constants.EnvNode + " environment variable should be set")
	}

	if !cfg.EnableIPAM && !cfg.EnableEgress {
		return errors.New("configuration error: both IPAM and egress are disabled")
	}

	clusterNetworks, err := netfilter.ParseClusterNetworks(cfg.ClusterNetworks)
	if err != nil {
		return fmt.Errorf("invalid --cluster-networks: %w", err)
	}

	if !clusterNetworks.IsEmpty() {
		setupLog.Info("using custom in-cluster networks for egress NAT", "networks", cfg.ClusterNetworks)
	}

	timeout := gracefulTimeout
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:         scheme,
		LeaderElection: false,
		Metrics: metricsserver.Options{
			BindAddress: cfg.MetricsAddr,
		},
		GracefulShutdownTimeout: &timeout,
		HealthProbeBindAddress:  cfg.HealthAddr,
	})
	if err != nil {
		return err
	}

	ctx := context.Background()
	if cfg.EnableEgress {
		if err := setupServiceCIDRCache(ctx, mgr.GetAPIReader(), mgr.GetCache()); err != nil {
			return err
		}
	}

	if err := mgr.AddHealthzCheck("ping", healthz.Ping); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("ping", healthz.Ping); err != nil {
		return err
	}

	exporter := nodenet.NewRouteExporter(cfg.ExportTableId, cfg.ProtocolId, ctrl.Log.WithName("route-exporter"))
	nodeIPAM := ipam.NewNodeIPAM(nodeName, ctrl.Log.WithName("node-ipam"), mgr, exporter)
	if cfg.EnableIPAM {
		watcher := &controllers.BlockRequestWatcher{
			Client:   mgr.GetClient(),
			NodeIPAM: nodeIPAM,
			NodeName: nodeName,
		}
		if err := watcher.SetupWithManager(mgr); err != nil {
			return err
		}
	}

	ipv4, ipv6, err := nodeIPAM.NodeInternalIP(ctx)
	if err != nil {
		return err
	}

	podNet := nodenet.NewPodNetwork(
		cfg.PodTableId,
		cfg.PodRulePrio,
		cfg.ProtocolId,
		ipv4,
		ipv6,
		cfg.CompatCalico,
		cfg.RegisterFromMain,
		ctrl.Log.WithName("pod-network"),
		cfg.EnableIPAM)
	if err := podNet.Init(); err != nil {
		return err
	}

	if cfg.EnableIPAM {
		podConfigs, err := podNet.List()
		if err != nil {
			return err
		}

		for _, c := range podConfigs {
			if err := nodeIPAM.Register(ctx, c.PoolName, c.ContainerId, c.IFace, c.IPv4, c.IPv6); err != nil {
				return err
			}
		}
		setupLog.Info("run GC for starting up")
		if err := nodeIPAM.GC(ctx); err != nil {
			return err
		}
	}

	os.Remove(cfg.SocketPath)
	l, err := net.Listen("unix", cfg.SocketPath)
	if err != nil {
		return err
	}
	server := runners.NewCoildServer(l, mgr, nodeIPAM, podNet, runners.NewNATSetup(cfg.EgressPort, clusterNetworks),
		cfg, grpcLogger, runners.ProcessLinkAlias, nodeName, clusterNetworks)
	if err := mgr.Add(server); err != nil {
		return err
	}

	if cfg.EnableEgress {
		egressWatcher := &controllers.EgressWatcher{
			Client:          mgr.GetClient(),
			NodeName:        nodeName,
			PodNet:          podNet,
			EgressPort:      cfg.EgressPort,
			Backend:         cfg.Backend,
			OriginatingOnly: cfg.OriginatingOnly,
			ClusterNetworks: clusterNetworks,
		}
		if err := egressWatcher.SetupWithManager(mgr); err != nil {
			return err
		}
	}

	ctx2 := ctrl.SetupSignalHandler()
	if err := indexing.SetupIndexForPodByNodeName(ctx2, mgr); err != nil {
		return err
	}

	setupLog.Info(fmt.Sprintf("starting manager (version: %s)", v2.Version()))
	if err := mgr.Start(ctx2); err != nil {
		setupLog.Error(err, "problem running manager")
		return err
	}

	return nil
}

// setupServiceCIDRCache checks access and registers the informer before the manager starts.
func setupServiceCIDRCache(ctx context.Context, reader client.Reader, informerCache cache.Cache) error {
	var l networkingv1.ServiceCIDRList
	if err := reader.List(ctx, &l); err != nil {
		return fmt.Errorf("failed to list ServiceCIDRs; check list/watch permissions on servicecidrs: %w", err)
	}
	if _, err := informerCache.GetInformer(ctx, &networkingv1.ServiceCIDR{}); err != nil {
		return err
	}
	return nil
}

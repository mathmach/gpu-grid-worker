package worker

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mathmach/gpu-grid-worker/pkg/domain/nodecore"
	"github.com/mathmach/gpu-grid-worker/pkg/protocol"
)

type AuthService struct {
	eng                    *Engine
	portal                 WorkerPortalPort
	browser                BrowserLauncher
	browserAuth            *pendingBrowserAuth
	lastCompletedAuthState string
}

type BootstrapService struct {
	eng                     *Engine
	bootstrap               NetworkBootstrapPort
	gatewayClient           GatewayClient
	archive                 ArchiveVerifier
	runtimeFS               RuntimeFS
	bootstrapMu             sync.Mutex
	runtimeMu               sync.Mutex
	runtimeOps              map[string]*runtimeInflight
	bootstrapURLs           []string
	discoveredBootstrapURLs []string
	bootstrapPubKeys        []string
	bootstrapVersion        uint64
	probedBackends          []string
	remotePackBackends      []string
}

type Scheduler struct {
	eng                   *Engine
	idle                  IdleDetector
	cachedIdleSec         atomic.Int64
	pauseMu               sync.Mutex
	idlePollInterval      time.Duration
	pauseDrainTimeout     time.Duration
	scheduleMode          nodecore.WorkerScheduleMode
	scheduleConfigured    bool
	idleThresholdSec      int
	idleStatus            string
	idleUnavailableLogged bool
	manualPaused          bool
	autoPaused            bool
	pauseDraining         bool
	drainGen              uint64
	drainCancel           context.CancelFunc
}

type TunnelCoordinator struct {
	eng             *Engine
	tunnel          TunnelDialer
	tunnelKeepalive KeepaliveTunnelDialer
	loopback        LoopbackTransport
	loopbackRelay   LoopbackRelayPort
	reconnectDelay  time.Duration
	activeSendJSON  func(protocol.ControlMsg) error
	activeStreams   *tunnelStreams
	relayStops      []func()
}

type EngineSupervisor struct {
	eng             *Engine
	rpc             RPCSupervisor
	boundRPC        BoundRPCSupervisor
	solo            SoloSupervisor
	soloPool        PoolSoloSupervisor
	backendFilter   DynamicBackendFilter
	modelCache      ModelCacheVerifier
	cacheInventory  ModelCacheInventoryPort
	soloBootTimeout time.Duration
	activeGPUs      []protocol.GpuInfo
	rpcGen          uint64
	rpcProc         RunningRPCProcess
	localPort       int
	reservedRPCPort int
	soloGen         uint64
	soloProc        RunningRPCProcess
	soloPort        int
	soloCancel      context.CancelFunc
	soloOpDone      chan struct{}
	meshPeerGen     uint64
	meshPeerCancel  context.CancelFunc
	meshPeerDone    chan struct{}
}

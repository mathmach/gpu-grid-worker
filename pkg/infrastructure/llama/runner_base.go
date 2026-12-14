package llama

import (
	"context"
	"strings"
	"time"

	"github.com/mathmach/gpu-grid-worker/pkg/domain/derr"
	"github.com/mathmach/gpu-grid-worker/pkg/domain/nodecore"
)

type BaseServerRunner struct {
	bootBreaker    *PoolBootCircuitBreaker
	baseEnv        []string
	startupTimeout time.Duration
	defaultTimeout time.Duration
}

func NewBaseServerRunner(defaultTimeout time.Duration) *BaseServerRunner {
	return &BaseServerRunner{
		bootBreaker:    NewPoolBootCircuitBreaker(3, 30*time.Second),
		startupTimeout: defaultTimeout,
		defaultTimeout: defaultTimeout,
	}
}

func (r *BaseServerRunner) SetBootBreaker(cb *PoolBootCircuitBreaker) {
	if r != nil {
		r.bootBreaker = cb
	}
}

func (r *BaseServerRunner) SetBaseEnv(env []string) {
	if r == nil {
		return
	}
	if len(env) == 0 {
		r.baseEnv = nil
		return
	}
	r.baseEnv = append([]string(nil), env...)
}

func (r *BaseServerRunner) SetStartupTimeout(timeout time.Duration) {
	if r != nil && timeout > 0 {
		r.startupTimeout = timeout
	}
}

func (r *BaseServerRunner) ResolveTimeout(override time.Duration) time.Duration {
	if override > 0 {
		return override
	}
	if r != nil && r.startupTimeout > 0 {
		return r.startupTimeout
	}
	if r != nil && r.defaultTimeout > 0 {
		return r.defaultTimeout
	}
	return 120 * time.Second
}

func (r *BaseServerRunner) SupportedBackendsForBinary(runtimeDir, binaryName string, backends ...nodecore.EngineBackend) []string {
	if FindExecutableRecursive(runtimeDir, binaryName) == "" {
		return nil
	}
	out := make([]string, len(backends))
	for i, b := range backends {
		out[i] = string(b)
	}
	return out
}

func (r *BaseServerRunner) LaunchTCP(
	ctx context.Context,
	binPath, processName string,
	backend nodecore.EngineBackend,
	libPath string,
	extraEnv []string,
	modelKey string,
	port int,
	timeout time.Duration,
	markBootOnTCP bool,
	buildArgs func(port int) ([]string, error),
) (*SupervisedProcess, error) {
	var breaker *PoolBootCircuitBreaker
	var baseEnv []string
	if r != nil {
		breaker = r.bootBreaker
		baseEnv = r.baseEnv
	}
	proc, _, err := LaunchLocalHTTPSubprocess(ctx, LocalHTTPLaunchSpec{
		BinaryPath:     binPath,
		ProcessName:    processName,
		Backend:        backend,
		BuildArgs:      buildArgs,
		LibraryPath:    libPath,
		ExtraEnv:       extraEnv,
		BaseEnv:        baseEnv,
		BootBreaker:    breaker,
		ModelKey:       modelKey,
		Port:           port,
		Readiness:      ReadinessTCP,
		StartupTimeout: r.ResolveTimeout(timeout),
		MarkBootReady:  markBootOnTCP,
		AllowPortRetry: true,
	})
	return proc, err
}

func (r *BaseServerRunner) BootBreaker() *PoolBootCircuitBreaker {
	if r == nil {
		return nil
	}
	return r.bootBreaker
}

func (r *BaseServerRunner) BaseEnv() []string {
	if r == nil {
		return nil
	}
	return r.baseEnv
}

type PoolFactoryBase struct {
	BinaryPath    string
	LDLibraryPath string
	MissingMsg    string
	Formats       []nodecore.ModelFormat
	Runner        *BaseServerRunner
}

func (f *PoolFactoryBase) SupportsFormat(format nodecore.ModelFormat) bool {
	if f == nil {
		return false
	}
	for _, allowed := range f.Formats {
		if format == allowed {
			return true
		}
	}
	return false
}

func (f *PoolFactoryBase) IsReady() bool {
	if f == nil {
		return false
	}
	_, ok := ResolveExecutableBinary(f.BinaryPath)
	return ok
}

func (f *PoolFactoryBase) ResolveLaunchBinaryAndLib(spec nodecore.PoolLaunchSpec) (string, string, error) {
	if f == nil {
		return "", "", derr.New(derr.CodeValidation, 400, "backend factory is not configured", nil)
	}
	binPath, ok := ResolveExecutableBinary(f.BinaryPath)
	if !ok {
		return "", "", derr.New(derr.CodeValidation, 400, f.MissingMsg, nil)
	}
	ldExtra := strings.TrimSpace(spec.LDLibraryPath)
	if ldExtra == "" {
		ldExtra = f.LDLibraryPath
	}
	return binPath, ldExtra, nil
}

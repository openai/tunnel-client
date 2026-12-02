package fx

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.uber.org/fx"

	"github.com/openai/tunnel-client/pkg/controlplane"
	"github.com/openai/tunnel-client/pkg/controlplane/internal"
	"github.com/openai/tunnel-client/pkg/healthstate"
	tclog "github.com/openai/tunnel-client/pkg/log"
	"github.com/openai/tunnel-client/pkg/mcpclient"
	"github.com/openai/tunnel-client/pkg/mcpserverinfo"
	"github.com/openai/tunnel-client/pkg/proxy"
	"github.com/openai/tunnel-client/pkg/runtimeconfig"
	"github.com/openai/tunnel-client/pkg/runtimeharpoon"
	"github.com/openai/tunnel-client/pkg/runtimeharpoon/hostbus"
	"github.com/openai/tunnel-client/pkg/runtimehealth"
	"github.com/openai/tunnel-client/pkg/tlsconfig"
	"github.com/openai/tunnel-client/pkg/types"
)

// Module wires control-plane polling into the Fx graph.
var Module = fx.Module(
	"controlplane",
	fx.Provide(newMetadataState, newTunnelServiceClient, newPoller, controlplane.NewPollHealth, controlplane.NewDeliveryHealth,
		fx.Annotate(func(s *controlplane.PollHealth) healthstate.Component { return s }, fx.ResultTags(`group:"runtime_health_components"`)),
		fx.Annotate(func(s *controlplane.DeliveryHealth) healthstate.Component { return s }, fx.ResultTags(`group:"runtime_health_components"`)),
		fx.Annotate(newStartupCatalogReadinessGate, fx.ResultTags(`group:"runtime_readiness_gates"`)),
	),
	fx.Invoke(runMetadataFetch, runPoller),
)

type fetcherParams struct {
	fx.In

	Config                          *runtimeconfig.ControlPlaneConfig
	MCPConfig                       *runtimeconfig.MCPConfig
	HarpoonRegistry                 runtimeharpoon.RegistryCounter `optional:"true"`
	TLSBundle                       *tlsconfig.Bundle
	Logging                         *runtimeconfig.LoggingConfig
	Logger                          *slog.Logger
	MeterProvider                   *sdkmetric.MeterProvider
	PollHealth                      *controlplane.PollHealth     `optional:"true"`
	DeliveryHealth                  *controlplane.DeliveryHealth `optional:"true"`
	LegacyHarpoonProtocolForTesting bool                         `name:"legacy_harpoon_protocol_for_testing" optional:"true"`
}

type clientResult struct {
	fx.Out

	Fetcher                        controlplane.Fetcher
	Responder                      controlplane.Responder
	ManagedCloudflareTunnelFetcher controlplane.ManagedCloudflareTunnelFetcher
	Client                         *internal.TunnelServiceClient
}

func newTunnelServiceClient(p fetcherParams) (clientResult, error) {
	if p.Config == nil {
		return clientResult{}, errors.New("controlplane: control-plane config is required")
	}
	var harpoonEnabled func() bool
	if p.HarpoonRegistry != nil {
		harpoonEnabled = func() bool {
			return p.HarpoonRegistry != nil && p.HarpoonRegistry.Count() > 0
		}
	}
	mcpServerInfoHeader, err := newMCPServerInfoHeaderProviderForPollChannels(
		p.MCPConfig,
		p.Config,
		harpoonEnabled,
		!p.LegacyHarpoonProtocolForTesting,
	)
	if err != nil {
		return clientResult{}, err
	}
	controlPlaneConfig := *p.Config
	controlPlaneConfig.MCPServerInfoHeader = mcpServerInfoHeader

	logger := p.Logger.With(tclog.FieldComponent, tclog.ComponentControlPlane)
	client, err := internal.NewTunnelServiceClient(context.Background(), &controlPlaneConfig, p.TLSBundle, logger, p.Logging, p.MeterProvider)
	if err != nil {
		return clientResult{}, err
	}
	client.ObserveHealth(p.PollHealth, p.DeliveryHealth)
	route := proxy.ResolveRoute(proxy.RouteKindControlPlane, "control-plane", p.Config.BaseURL, p.Config.HTTPProxy, p.Config.HTTPProxySource, os.LookupEnv)
	logFields := []any{
		slog.String("route_kind", string(route.Kind)),
		slog.String("route_name", route.Name),
		slog.String("target_host", route.TargetHostPort),
	}
	logFields = append(logFields, proxy.LogFields(route)...)
	logger.InfoContext(context.Background(), "control-plane route resolved", logFields...)

	return clientResult{
		Fetcher:                        client,
		Responder:                      client,
		ManagedCloudflareTunnelFetcher: client,
		Client:                         client,
	}, nil
}

func newMCPServerInfoHeaderProviderForPollChannels(
	mcpConfig *runtimeconfig.MCPConfig,
	controlPlane *runtimeconfig.ControlPlaneConfig,
	harpoonEnabled func() bool,
	harpoonStateless bool,
) (func() (string, error), error) {
	effectiveConfig := mcpConfigForPollChannels(mcpConfig, controlPlane)
	harpoonAllowed := controlPlane == nil || !controlPlane.PollChannelsConfigured || slices.Contains(controlPlane.PollChannels, types.ChannelHarpoon)
	if len(effectiveConfig.ChannelBindings) > 0 {
		if _, err := buildMCPServerInfoHeader(effectiveConfig, false, harpoonStateless); err != nil {
			return nil, err
		}
	}
	// A registry can gain its first target after startup through OAuth or host
	// registration. Validate that future enabled shape before any request can
	// depend on it.
	if harpoonEnabled != nil && harpoonAllowed {
		if _, err := buildMCPServerInfoHeader(effectiveConfig, true, harpoonStateless); err != nil {
			return nil, err
		}
	}
	provider := func() (string, error) {
		enabled := harpoonAllowed && harpoonEnabled != nil && harpoonEnabled()
		return buildMCPServerInfoHeader(effectiveConfig, enabled, harpoonStateless)
	}
	return provider, nil
}

func mcpConfigForPollChannels(mcpConfig *runtimeconfig.MCPConfig, controlPlane *runtimeconfig.ControlPlaneConfig) *runtimeconfig.MCPConfig {
	if mcpConfig == nil || controlPlane == nil || !controlPlane.PollChannelsConfigured {
		return mcpConfig
	}
	filtered := *mcpConfig
	filtered.ChannelBindings = nil
	for _, binding := range mcpConfig.ChannelBindings {
		if slices.Contains(controlPlane.PollChannels, binding.Channel.Canonical()) {
			filtered.ChannelBindings = append(filtered.ChannelBindings, binding)
		}
	}
	if !slices.Contains(controlPlane.PollChannels, types.DefaultChannel) {
		filtered.AllowNoMain = true
	}
	return &filtered
}

func buildMCPServerInfoHeader(mcpConfig *runtimeconfig.MCPConfig, harpoonEnabled, harpoonStateless bool) (string, error) {
	if mcpConfig == nil {
		return "", errors.New("controlplane: MCP config is required")
	}

	bindings := mcpConfig.ChannelBindings
	if len(bindings) == 0 && !mcpConfig.AllowNoMain {
		bindings = []runtimeconfig.MCPChannelBinding{{
			Channel:       types.DefaultChannel,
			TransportKind: mcpConfig.TransportKind,
		}}
	}

	declarations := make([]mcpserverinfo.Declaration, 0, len(bindings)+1)
	for _, binding := range bindings {
		if binding.Channel.String() == "" {
			return "", errors.New("controlplane: build MCP server info: channel name is required")
		}
		channel, err := types.NormalizeChannel(binding.Channel.String())
		if err != nil {
			return "", fmt.Errorf("controlplane: build MCP server info: %w", err)
		}
		processAffinity, err := processAffinityForTransport(binding.TransportKind)
		if err != nil {
			return "", err
		}
		declarations = append(declarations, mcpserverinfo.Declaration{
			Name:            channel.String(),
			Stateless:       binding.Stateless,
			ProcessAffinity: processAffinity,
		})
	}

	if harpoonEnabled {
		// Harpoon is routable only while its registry contains a target, and its
		// transport accepts self-contained MCP requests while its target
		// registry remains process-local in-memory state.
		declarations = append(declarations, mcpserverinfo.Declaration{
			Name:            types.ChannelHarpoon.String(),
			Stateless:       harpoonStateless,
			ProcessAffinity: true,
		})
	}
	if len(declarations) == 0 {
		return "", errors.New("controlplane: build MCP server info: at least one routable channel is required")
	}
	header, err := mcpserverinfo.Build(declarations)
	if err != nil {
		return "", fmt.Errorf("controlplane: build MCP server info: %w", err)
	}
	return header, nil
}

func processAffinityForTransport(kind runtimeconfig.MCPTransportKind) (bool, error) {
	switch kind {
	case "", runtimeconfig.MCPTransportHTTPStreamable:
		return false, nil
	case runtimeconfig.MCPTransportStdio, runtimeconfig.MCPTransportInMemory:
		return true, nil
	default:
		return false, fmt.Errorf("controlplane: build MCP server info: unsupported MCP transport %q", kind)
	}
}

type pollerParams struct {
	fx.In

	Config             *runtimeconfig.ControlPlaneConfig
	PolledCommandQueue controlplane.PolledCommandQueue
	Fetcher            controlplane.Fetcher
	Logger             *slog.Logger
	MeterProvider      *sdkmetric.MeterProvider
	Health             *controlplane.PollHealth  `optional:"true"`
	QueueHealth        *controlplane.QueueHealth `optional:"true"`
}

func newPoller(p pollerParams) (internal.Poller, error) {
	logger := p.Logger.With(tclog.FieldComponent, tclog.ComponentControlPlane)
	if p.PolledCommandQueue == nil {
		panic("controlplane poller: dispatcher queue is nil")
	}
	queue := &queueAdapter{
		queue:  p.PolledCommandQueue,
		logger: logger,
		health: p.QueueHealth,
	}
	meter := p.MeterProvider.Meter("controlplane")
	pollTimeout := p.Config.PollTimeoutOrDefault()
	return internal.NewPoller(queue, p.Fetcher, logger, meter, pollTimeout, p.Config.PollDeadlineGuardrail, p.Config.PollBackoffMin, p.Config.PollBackoffMax, p.Health)
}

type runnerParams struct {
	fx.In

	Lifecycle      fx.Lifecycle
	Logger         *slog.Logger
	Poller         internal.Poller
	MCPConfig      *runtimeconfig.MCPConfig          `optional:"true"`
	MCPProbeState  *mcpclient.ProbeState             `optional:"true"`
	ControlPlane   *runtimeconfig.ControlPlaneConfig `optional:"true"`
	StartupCatalog *hostbus.StartupCatalogState      `optional:"true"`
	HostBus        hostbus.HostRegistrationBus       `optional:"true"`
}

type metadataParams struct {
	fx.In

	Lifecycle     fx.Lifecycle
	Logger        *slog.Logger
	Client        *internal.TunnelServiceClient
	MetadataState *controlplane.MetadataState
	Config        *runtimeconfig.ControlPlaneConfig
	MeterProvider *sdkmetric.MeterProvider
}

func newMetadataState() *controlplane.MetadataState {
	return controlplane.NewMetadataState()
}

func runMetadataFetch(p metadataParams) error {
	logger := p.Logger.With(tclog.FieldComponent, tclog.ComponentControlPlane)
	counter, err := p.MeterProvider.Meter("controlplane").Int64Counter(
		"tunnel_client_upgrade_guidance",
		metric.WithDescription("Startup upgrade recommendations and requirements received from the tunnel service."),
	)
	if err != nil {
		return err
	}

	if allowance := p.Config.StartupUpgradeCheckTimeout(); allowance > 0 {
		p.Lifecycle.Append(fx.Hook{OnStart: func(ctx context.Context) error {
			timeout := allowance
			if deadline, ok := ctx.Deadline(); ok {
				// Respect a shorter caller deadline and leave time for later hooks.
				if remaining := time.Until(deadline); remaining <= allowance {
					timeout = remaining / 2
				}
			}
			fetchCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			if err := p.fetchMetadata(fetchCtx, logger, counter); err != nil {
				return err
			}
			return ctx.Err()
		}})
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	p.Lifecycle.Append(fx.Hook{
		OnStart: func(context.Context) error {
			go func() {
				defer close(done)
				_ = p.fetchMetadata(ctx, logger, counter)
			}()
			return nil
		},
		OnStop: func(stopCtx context.Context) error {
			cancel()
			select {
			case <-done:
				return nil
			case <-stopCtx.Done():
				return stopCtx.Err()
			}
		},
	})
	return nil
}

func (p metadataParams) fetchMetadata(ctx context.Context, logger *slog.Logger, counter metric.Int64Counter) error {
	metadata, err := p.Client.FetchTunnelMetadata(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil
		}
		attrs := []any{slog.String("error", err.Error())}
		if statusErr, ok := errors.AsType[*internal.MetadataStatusError](err); ok {
			attrs = append(attrs, slog.Int("status_code", statusErr.StatusCode()), slog.String("status", statusErr.Status()))
			if statusErr.Code() != "" {
				attrs = append(attrs, slog.String("error_code", statusErr.Code()))
			}
			if statusErr.Message() != "" {
				attrs = append(attrs, slog.String("error_message", statusErr.Message()))
			}
			if statusErr.Mitigation() != "" {
				attrs = append(attrs, slog.String("mitigation", statusErr.Mitigation()))
			}
		}
		logger.WarnContext(ctx, "tunnel metadata fetch failed", attrs...)
		p.MetadataState.Set(nil, err)
		return nil
	}

	p.MetadataState.Set(&controlplane.TunnelMetadata{
		ID:            metadata.ID,
		Name:          metadata.Name,
		Description:   metadata.Description,
		ClientRelease: metadata.ClientRelease,
	}, nil)
	logger.InfoContext(ctx, "tunnel metadata fetched",
		slog.String("tunnel_id", metadata.ID),
		slog.String("name", metadata.Name),
		slog.String("description", metadata.Description),
	)

	guidance := metadata.ClientRelease
	if guidance == nil || (guidance.Upgrade != "recommended" && guidance.Upgrade != "required") {
		return nil
	}
	level, action := slog.LevelWarn, "continue"
	var upgradeErr error
	if guidance.Upgrade == "required" {
		level = slog.LevelError
		if p.Config.ExitOnRequiredUpgrade {
			action = "exit"
			upgradeErr = fmt.Errorf("tunnel-client upgrade required: install %s before restarting",
				cmp.Or(guidance.LatestStable.Version, "the latest stable release"))
		}
	}
	counter.Add(ctx, 1, metric.WithAttributes(
		attribute.String("upgrade", guidance.Upgrade),
		attribute.String("action", action),
	))
	attrs := []slog.Attr{
		slog.String("upgrade", guidance.Upgrade),
		slog.String("action", action),
		slog.String("latest_stable_version", guidance.LatestStable.Version),
		slog.String("latest_stable_released_at", guidance.LatestStable.ReleasedAt),
	}
	if current := guidance.Current; current != nil {
		attrs = append(attrs, slog.String("current_version", current.Version), slog.String("current_released_at", current.ReleasedAt))
	}
	logger.LogAttrs(ctx, level, "tunnel-client upgrade "+guidance.Upgrade, attrs...)
	return upgradeErr
}

func runPoller(p runnerParams) error {
	logger := p.Logger.With(tclog.FieldComponent, tclog.ComponentControlPlane)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	p.Lifecycle.Append(fx.Hook{
		OnStart: func(context.Context) error {
			logger.InfoContext(ctx, "starting control-plane poller")
			go func() {
				defer close(done)
				if !waitForMCPStartupBeforePolling(ctx, p.MCPConfig, p.MCPProbeState, logger) {
					return
				}
				if !waitForStartupCatalogBeforePolling(ctx, p.ControlPlane, p.StartupCatalog, p.HostBus, logger) {
					return
				}
				p.Poller.Run(ctx)
			}()
			return nil
		},
		OnStop: func(stopCtx context.Context) error {
			logger.InfoContext(ctx, "stopping control-plane poller")
			cancel()
			select {
			case <-done:
				return nil
			case <-stopCtx.Done():
				return stopCtx.Err()
			}
		},
	})

	return nil
}

// Unscoped pollers can consume Harpoon work as soon as their first poll starts.
// Wait for discovery and target registration, including an acknowledged empty
// catalog for non-OAuth deployments. A target count alone cannot distinguish a
// complete catalog from static targets registered before OAuth discovery.
func waitForStartupCatalogBeforePolling(
	ctx context.Context,
	controlPlane *runtimeconfig.ControlPlaneConfig,
	catalog *hostbus.StartupCatalogState,
	bus hostbus.HostRegistrationBus,
	logger *slog.Logger,
) bool {
	if !requiresStartupCatalog(controlPlane, catalog, bus) {
		return ctx.Err() == nil
	}
	logger.InfoContext(ctx, "waiting for startup catalog before first control-plane poll")
	if err := catalog.Wait(ctx); err != nil {
		if ctx.Err() == nil {
			logger.ErrorContext(ctx, "startup catalog failed; control-plane polling disabled",
				slog.String("error", tclog.ErrorForLog(err)),
			)
		}
		return false
	}
	return ctx.Err() == nil
}

func requiresStartupCatalog(
	controlPlane *runtimeconfig.ControlPlaneConfig,
	catalog *hostbus.StartupCatalogState,
	bus hostbus.HostRegistrationBus,
) bool {
	// Isolated/custom graphs without startup discovery retain their behavior.
	if catalog == nil {
		return false
	}
	// Legacy embedded publishers cannot acknowledge registration. The stricter
	// startup boundary is additive; preserve those custom graphs' behavior.
	if bus != nil && !hostbus.SupportsAcknowledgement(bus) {
		return false
	}
	if controlPlane != nil && controlPlane.PollChannelsConfigured && !slices.Contains(controlPlane.PollChannels, types.ChannelHarpoon) {
		return false
	}
	return true
}

type startupCatalogReadinessParams struct {
	fx.In

	ControlPlane   *runtimeconfig.ControlPlaneConfig `optional:"true"`
	StartupCatalog *hostbus.StartupCatalogState      `optional:"true"`
	HostBus        hostbus.HostRegistrationBus       `optional:"true"`
}

type startupCatalogReadinessGate struct {
	catalog *hostbus.StartupCatalogState
}

func newStartupCatalogReadinessGate(p startupCatalogReadinessParams) runtimehealth.ReadinessGate {
	gate := &startupCatalogReadinessGate{}
	if requiresStartupCatalog(p.ControlPlane, p.StartupCatalog, p.HostBus) {
		gate.catalog = p.StartupCatalog
	}
	return gate
}

func (g *startupCatalogReadinessGate) Readiness() (bool, string) {
	if g.catalog == nil {
		return true, ""
	}
	done, _, err := g.catalog.Snapshot()
	if !done {
		return false, "startup catalog pending"
	}
	if err != nil {
		return false, "startup catalog failed"
	}
	return true, ""
}

// waitForMCPStartupBeforePolling preserves the legacy immediate-poll behavior
// unless the operator explicitly enables the main MCP listener startup wait.
// The probe owns the configured timeout and always settles its state on
// exhaustion, so a failed gate is fail-open for polling but remains visible to
// readiness through ProbeState.
func waitForMCPStartupBeforePolling(
	ctx context.Context,
	mcpConfig *runtimeconfig.MCPConfig,
	probeState *mcpclient.ProbeState,
	logger *slog.Logger,
) bool {
	if mcpConfig == nil || mcpConfig.StartupWaitTimeout <= 0 {
		return true
	}
	if probeState == nil {
		if logger != nil {
			logger.WarnContext(ctx, "MCP startup wait enabled without probe state; starting control-plane poller")
		}
		return true
	}
	if logger != nil {
		logger.InfoContext(ctx, "waiting for MCP startup probe before first control-plane poll",
			slog.Duration("timeout", mcpConfig.StartupWaitTimeout),
		)
	}
	if err := probeState.WaitUntilDone(ctx); err != nil {
		return false
	}
	if _, probeErr, ok := probeState.Wait(0); ok && probeErr != nil && logger != nil {
		if mcpclient.IsAuthRequiredProbeError(probeErr) {
			logger.InfoContext(ctx, "MCP server requires authentication; starting control-plane poller")
		} else {
			logger.WarnContext(ctx, "MCP startup probe completed with failure; starting control-plane poller for compatibility",
				slog.String("error", tclog.ErrorForLog(probeErr)),
			)
		}
	}
	return true
}

type queueAdapter struct {
	queue  controlplane.PolledCommandQueue
	logger *slog.Logger
	health *controlplane.QueueHealth
}

func (q *queueAdapter) Capacity() int {
	return cap(q.queue)
}

func (q *queueAdapter) Length() int {
	return len(q.queue)
}

func (q *queueAdapter) Enqueue(ctx context.Context, cmd controlplane.PolledCommand) bool {
	select {
	case <-ctx.Done():
		return false
	case q.queue <- cmd:
		q.health.Enqueued(time.Now())
		return true
	}
}

func (q *queueAdapter) Backpressure(now time.Time, active bool) { q.health.Backpressure(now, active) }

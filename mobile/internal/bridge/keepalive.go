package bridge

import (
	"context"
	"encoding/json"
	"strings"
	"time"
)

const (
	defaultKeepAlivePollInterval = 10 * time.Second
	keepAliveTitle               = "Decision Studio 已连接 Hub"
	keepAliveSubtitle            = "后台保持连接，支持电脑端原图浏览"
)

// KeepAliveOptions is the native request to configure background keep-alive
// and screen-awake behavior.
type KeepAliveOptions struct {
	Enabled   bool   `json:"enabled"`
	KeepAwake bool   `json:"keep_awake"`
	Title     string `json:"title,omitempty"`
	Subtitle  string `json:"subtitle,omitempty"`
}

// KeepAliveState is the native-reported state for keep-alive, keep-awake and
// battery optimization status.
type KeepAliveState struct {
	KeepAliveActive            bool `json:"keep_alive_active"`
	KeepAwakeActive            bool `json:"keep_awake_active"`
	BatteryOptimizationIgnored bool `json:"battery_optimization_ignored"`
	NotificationGranted        bool `json:"notification_granted"`
}

// KeepAliveStatus is the merged bridge config + native keep-alive status
// returned in GET /_mobile/status.
type KeepAliveStatus struct {
	Enabled                    bool   `json:"enabled"`
	KeepAwake                  bool   `json:"keep_awake"`
	IdleMinutes                int    `json:"idle_minutes"`
	IdlePaused                 bool   `json:"idle_paused"`
	IdleRemainingSec           int    `json:"idle_remaining_sec"`
	KeepAliveActive            bool   `json:"keep_alive_active"`
	KeepAwakeActive            bool   `json:"keep_awake_active"`
	BatteryOptimizationIgnored bool   `json:"battery_optimization_ignored"`
	NotificationGranted        bool   `json:"notification_granted"`
	LastError                  string `json:"last_error,omitempty"`
}

// KeepAliveProvider is an optional PhotoLibrary extension implemented by the
// native iOS/Android plugins and MockPhotoLibrary.
type KeepAliveProvider interface {
	SetKeepAlive(ctx context.Context, opts KeepAliveOptions) (KeepAliveState, error)
	GetKeepAliveState(ctx context.Context) (KeepAliveState, error)
	RequestIgnoreBatteryOptimizations(ctx context.Context) error
}

func (b *Bridge) keepAliveNowTime() time.Time {
	if b != nil && b.keepAliveNow != nil {
		return b.keepAliveNow()
	}
	return time.Now()
}

func (b *Bridge) markActivity() {
	if b == nil {
		return
	}
	now := b.keepAliveNowTime()
	b.keepAliveMu.Lock()
	b.lastActivityAt = now
	b.idlePaused = false
	b.keepAliveMu.Unlock()
}

func (b *Bridge) keepAliveProvider() KeepAliveProvider {
	if b == nil || b.lib == nil {
		return nil
	}
	p, _ := b.lib.(KeepAliveProvider)
	return p
}

// SyncKeepAlive pushes the current effective keep-alive/keep-awake options to
// the native plugin.
func (b *Bridge) SyncKeepAlive(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	provider := b.keepAliveProvider()
	if provider == nil {
		return
	}
	cfg := b.Config()
	now := b.keepAliveNowTime()
	b.keepAliveMu.Lock()
	if b.lastActivityAt.IsZero() {
		b.lastActivityAt = now
	}
	idlePaused := b.idlePaused
	b.keepAliveMu.Unlock()
	syncRunning := b.SyncStatus().Running
	keepAlive := (cfg.KeepAliveEnabled && strings.TrimSpace(cfg.HubURL) != "" && !idlePaused) || syncRunning
	keepAwake := cfg.KeepAwakeEnabled || syncRunning
	opts := KeepAliveOptions{
		Enabled:   keepAlive,
		KeepAwake: keepAwake,
		Title:     keepAliveTitle,
		Subtitle:  keepAliveSubtitle,
	}
	state, err := provider.SetKeepAlive(ctx, opts)
	b.keepAliveMu.Lock()
	if err != nil {
		b.lastKeepAliveErr = err.Error()
	} else {
		b.lastKeepAliveErr = ""
		b.lastKeepAliveState = state
	}
	b.keepAliveMu.Unlock()
}

func (b *Bridge) keepAliveStatus(ctx context.Context) KeepAliveStatus {
	cfg := b.Config()
	syncRunning := b.SyncStatus().Running
	b.streamsMu.Lock()
	activeStreams := len(b.activeStreams)
	b.streamsMu.Unlock()
	b.keepAliveMu.Lock()
	paused := b.idlePaused
	last := b.lastActivityAt
	cached := b.lastKeepAliveState
	errMsg := b.lastKeepAliveErr
	b.keepAliveMu.Unlock()
	st := KeepAliveStatus{
		Enabled:                    cfg.KeepAliveEnabled,
		KeepAwake:                  cfg.KeepAwakeEnabled,
		IdleMinutes:                cfg.KeepAliveIdleMinutes,
		IdlePaused:                 paused,
		KeepAliveActive:            cached.KeepAliveActive,
		KeepAwakeActive:            cached.KeepAwakeActive,
		BatteryOptimizationIgnored: cached.BatteryOptimizationIgnored,
		NotificationGranted:        cached.NotificationGranted,
		LastError:                  errMsg,
	}
	if provider := b.keepAliveProvider(); provider != nil && ctx != nil {
		pctx := ctx
		var cancel context.CancelFunc
		if _, ok := ctx.Deadline(); !ok {
			pctx, cancel = context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
		}
		if native, err := provider.GetKeepAliveState(pctx); err == nil {
			st.KeepAliveActive = native.KeepAliveActive
			st.KeepAwakeActive = native.KeepAwakeActive
			st.BatteryOptimizationIgnored = native.BatteryOptimizationIgnored
			st.NotificationGranted = native.NotificationGranted
			st.LastError = ""
			b.keepAliveMu.Lock()
			b.lastKeepAliveState = native
			b.lastKeepAliveErr = ""
			b.keepAliveMu.Unlock()
		} else if st.LastError == "" {
			st.LastError = err.Error()
		}
	}
	if cfg.KeepAliveEnabled && cfg.KeepAliveIdleMinutes > 0 && !paused && !syncRunning {
		total := cfg.KeepAliveIdleMinutes * 60
		if activeStreams > 0 {
			st.IdleRemainingSec = total
		} else {
			now := b.keepAliveNowTime()
			if last.IsZero() {
				last = now
			}
			rem := total - int(now.Sub(last).Seconds())
			if rem < 0 {
				rem = 0
			}
			if rem > total {
				rem = total
			}
			st.IdleRemainingSec = rem
		}
	}
	return st
}

// RequestIgnoreBatteryOptimizations asks the native provider to open the
// Android battery optimization allowlist flow. On non-Android platforms or
// when unsupported it returns supported=false, nil.
func (b *Bridge) RequestIgnoreBatteryOptimizations(ctx context.Context) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	provider := b.keepAliveProvider()
	if provider == nil {
		return false, nil
	}
	info, _ := b.nativeDeviceInfo(ctx)
	if strings.ToLower(strings.TrimSpace(info.Platform)) != "android" {
		return false, nil
	}
	if err := provider.RequestIgnoreBatteryOptimizations(ctx); err != nil {
		return true, err
	}
	return true, nil
}

// OnAppForeground refreshes activity, clears idle pause, re-applies keep-alive,
// wakes the SSE event loop immediately and warms the local media server.
func (b *Bridge) OnAppForeground() {
	b.markActivity()
	b.keepAliveMu.Lock()
	b.idlePaused = false
	b.keepAliveMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	b.SyncKeepAlive(ctx)
	cancel()
	cfg := b.Config()
	if strings.TrimSpace(cfg.HubURL) != "" {
		b.notifyEventLoop()
	}
	go func() {
		mctx, mcancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer mcancel()
		_, _ = b.ensureMediaServer(mctx)
	}()
	go b.recheckNetworkOnForeground()
}

// OnAppBackground refreshes the last-activity timestamp so the idle power-save
// countdown starts from the moment the app went to background.
func (b *Bridge) OnAppBackground() {
	b.markActivity()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	b.SyncKeepAlive(ctx)
	cancel()
}

func (b *Bridge) startKeepAliveMonitor(ctx context.Context) {
	if b == nil || ctx == nil {
		return
	}
	interval := b.keepAlivePollInterval
	if interval <= 0 {
		interval = defaultKeepAlivePollInterval
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				b.checkIdleKeepAlive(ctx)
			}
		}
	}()
}

func (b *Bridge) checkIdleKeepAlive(ctx context.Context) {
	cfg := b.Config()
	if !cfg.KeepAliveEnabled || cfg.KeepAliveIdleMinutes <= 0 {
		return
	}
	if b.SyncStatus().Running {
		return
	}
	b.streamsMu.Lock()
	activeStreams := len(b.activeStreams)
	b.streamsMu.Unlock()
	if activeStreams > 0 {
		return
	}
	now := b.keepAliveNowTime()
	b.keepAliveMu.Lock()
	if b.idlePaused {
		b.keepAliveMu.Unlock()
		return
	}
	last := b.lastActivityAt
	if last.IsZero() {
		last = now
		b.lastActivityAt = now
	}
	if now.Sub(last) < time.Duration(cfg.KeepAliveIdleMinutes)*time.Minute {
		b.keepAliveMu.Unlock()
		return
	}
	b.idlePaused = true
	b.keepAliveMu.Unlock()
	b.SyncKeepAlive(ctx)
	data, _ := json.Marshal(map[string]any{
		"reason":       "idle_timeout",
		"idle_minutes": cfg.KeepAliveIdleMinutes,
		"idle_paused":  true,
	})
	b.emitHubEvent(HubEvent{Event: "mobile.keepalive", Data: string(data)})
}

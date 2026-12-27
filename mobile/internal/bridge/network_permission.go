package bridge

import (
	"context"
	"encoding/json"
	"strings"
	"time"
)

func defaultNetworkPermissionState() NetworkPermissionState {
	return NetworkPermissionState{
		Status:        "ok",
		WifiConnected: true,
		PathSatisfied: true,
	}
}

func normalizeNetworkPermissionState(st NetworkPermissionState) NetworkPermissionState {
	st.Status = strings.TrimSpace(st.Status)
	st.Detail = strings.TrimSpace(st.Detail)
	if st.Status == "" {
		st.Status = "unknown"
	}
	return st
}

func (b *Bridge) networkPermissionProvider() NetworkPermissionProvider {
	if b == nil || b.lib == nil {
		return nil
	}
	p, _ := b.lib.(NetworkPermissionProvider)
	return p
}

// CheckNetworkPermission queries the native plugin and caches the latest
// permission snapshot. When probe is true the native side performs a strictly
// local LAN probe to trigger system permission prompts.
func (b *Bridge) CheckNetworkPermission(ctx context.Context, probe bool) (NetworkPermissionState, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	provider := b.networkPermissionProvider()
	if provider == nil {
		st := defaultNetworkPermissionState()
		b.storeNetworkPermission(st)
		return st, nil
	}
	st, err := provider.CheckNetworkPermission(ctx, probe)
	if err != nil {
		return NetworkPermissionState{Status: "unknown", Detail: err.Error()}, err
	}
	st = normalizeNetworkPermissionState(st)
	b.storeNetworkPermission(st)
	return st, nil
}

func (b *Bridge) storeNetworkPermission(st NetworkPermissionState) {
	if b == nil {
		return
	}
	b.networkPermMu.Lock()
	b.networkPermission = &st
	b.networkPermMu.Unlock()
}

func (b *Bridge) currentNetworkPermissionState() NetworkPermissionState {
	b.networkPermMu.Lock()
	defer b.networkPermMu.Unlock()
	if b.networkPermission != nil {
		return *b.networkPermission
	}
	return defaultNetworkPermissionState()
}

// networkPermissionStatus returns the cached snapshot, lazily pulling a
// non-probe check once when no status is cached yet.
func (b *Bridge) networkPermissionStatus(ctx context.Context) NetworkPermissionState {
	if ctx == nil {
		ctx = context.Background()
	}
	b.networkPermMu.Lock()
	if b.networkPermission != nil {
		st := *b.networkPermission
		b.networkPermMu.Unlock()
		return st
	}
	b.networkPermMu.Unlock()
	provider := b.networkPermissionProvider()
	if provider == nil {
		st := defaultNetworkPermissionState()
		b.storeNetworkPermission(st)
		return st
	}
	pctx := ctx
	var cancel context.CancelFunc
	if _, ok := ctx.Deadline(); !ok {
		pctx, cancel = context.WithTimeout(ctx, 1500*time.Millisecond)
		defer cancel()
	}
	st, err := provider.CheckNetworkPermission(pctx, false)
	if err != nil {
		return NetworkPermissionState{Status: "unknown", Detail: err.Error()}
	}
	st = normalizeNetworkPermissionState(st)
	b.storeNetworkPermission(st)
	return st
}

// OpenAppSettings opens the OS app settings page for Decision Studio.
func (b *Bridge) OpenAppSettings(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	provider := b.networkPermissionProvider()
	if provider == nil {
		return nil
	}
	return provider.OpenAppSettings(ctx)
}

func (b *Bridge) isEventConnected() bool {
	return b != nil && b.eventConnected.Load()
}

func (b *Bridge) isIOSPlatform(ctx context.Context) bool {
	info, _ := b.nativeDeviceInfo(ctx)
	return strings.EqualFold(strings.TrimSpace(info.Platform), "ios")
}

// isIOSNetworkPermissionError reports whether an upstream dial error likely
// came from missing iOS wireless-data or local-network permission.
func isIOSNetworkPermissionError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no route to host") || strings.Contains(msg, "operation not permitted")
}

// NetworkPermissionErrorHint returns a user-facing hint for an iOS permission
// related connection error, or "" when no hint applies.
func (b *Bridge) NetworkPermissionErrorHint(ctx context.Context, err error) string {
	if b == nil || !isIOSNetworkPermissionError(err) || !b.isIOSPlatform(ctx) {
		return ""
	}
	return "请检查 iPhone 网络权限（系统设置 → 无线数据 / 本地网络）"
}

// RecheckNetworkPermissionOnForeground refreshes permission state without a
// probe and emits mobile.network. It reconnects the Hub event loop when the
// permission has recovered to ok.
func (b *Bridge) recheckNetworkOnForeground() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := b.CheckNetworkPermission(ctx, false)
	if err != nil {
		st = b.currentNetworkPermissionState()
	}
	data, _ := json.Marshal(st)
	b.emitHubEvent(HubEvent{Event: "mobile.network", Data: string(data)})
	if err == nil && st.Status == "ok" {
		cfg := b.Config()
		if strings.TrimSpace(cfg.HubURL) != "" && !b.isEventConnected() {
			b.notifyEventLoop()
		}
	}
}

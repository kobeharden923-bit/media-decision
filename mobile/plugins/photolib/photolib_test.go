package photolib

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"media-decision-mobile/internal/bridge"
)

type mockCall struct {
	Method string
	Args   map[string]any
}

type mockCaller struct {
	calls   []mockCall
	replies map[string]any
	err     error
}

func (m *mockCaller) Call(ctx context.Context, method string, args any, reply any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	rawArgs, err := json.Marshal(args)
	if err != nil {
		return err
	}
	var argMap map[string]any
	if err := json.Unmarshal(rawArgs, &argMap); err != nil {
		return err
	}
	m.calls = append(m.calls, mockCall{Method: method, Args: argMap})
	if m.err != nil {
		return m.err
	}
	resolved, ok := m.replies[method]
	if !ok {
		return errors.New("no mock reply for " + method)
	}
	// Simulate the JSON round trip mygo.Native performs.
	rawReply, err := json.Marshal(resolved)
	if err != nil {
		return err
	}
	if reply != nil {
		return json.Unmarshal(rawReply, reply)
	}
	return nil
}

func TestRequestPermissionMapping(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		status string
		want   bridge.PermissionStatus
	}{
		{"authorized", bridge.PermissionAuthorized},
		{"limited", bridge.PermissionLimited},
		{"denied", bridge.PermissionDenied},
	}
	for _, tc := range cases {
		mc := &mockCaller{replies: map[string]any{
			"requestPermission": map[string]any{"status": tc.status},
		}}
		lib := NewWithCaller(mc)
		got, err := lib.RequestPermission(ctx)
		if err != nil {
			t.Fatalf("status %q: %v", tc.status, err)
		}
		if got != tc.want {
			t.Fatalf("status %q -> %q want %q", tc.status, got, tc.want)
		}
		if len(mc.calls) != 1 || mc.calls[0].Method != "requestPermission" {
			t.Fatalf("unexpected call: %+v", mc.calls)
		}
	}
	mc := &mockCaller{replies: map[string]any{
		"requestPermission": map[string]any{"status": "bogus"},
	}}
	if _, err := NewWithCaller(mc).RequestPermission(ctx); err == nil {
		t.Fatal("unknown permission status should error")
	}
}

func TestScanAssetsEncodingAndMapping(t *testing.T) {
	mc := &mockCaller{replies: map[string]any{
		"scanAssets": map[string]any{
			"items": []map[string]any{
				{
					"localId": "image:42", "filename": "IMG_0042.JPG", "albumName": "DCIM",
					"mediaType": "image", "size": int64(12345), "takenAt": int64(1700000000),
					"width": 4032, "height": 3024, "duration": 0,
				},
				{
					"localId": "video:7", "filename": "VID_0007.MOV", "albumName": "Travel",
					"mediaType": "video", "size": int64(98765), "takenAt": int64(1700000100),
					"width": 1920, "height": 1080, "duration": 12.5,
				},
			},
			"hasMore": true,
		},
	}}
	lib := NewWithCaller(mc)
	page, err := lib.ScanAssets(context.Background(), bridge.ScanRequest{
		SinceTimestamp: 1700000000, Offset: 200, Limit: 200,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(mc.calls) != 1 || mc.calls[0].Method != "scanAssets" {
		t.Fatalf("unexpected call: %+v", mc.calls)
	}
	gotArgs := mc.calls[0].Args
	if gotArgs["sinceTimestamp"] != float64(1700000000) || gotArgs["offset"] != float64(200) || gotArgs["limit"] != float64(200) {
		t.Fatalf("args encoding mismatch: %+v", gotArgs)
	}
	if !page.HasMore || len(page.Items) != 2 {
		t.Fatalf("page mismatch: %+v", page)
	}
	if page.Items[0].LocalID != "image:42" || page.Items[0].Filename != "IMG_0042.JPG" ||
		page.Items[0].AlbumName != "DCIM" || page.Items[0].MediaType != "image" ||
		page.Items[0].Size != 12345 || page.Items[0].TakenAt != 1700000000 ||
		page.Items[0].Width != 4032 || page.Items[0].Height != 3024 {
		t.Fatalf("image mapping mismatch: %+v", page.Items[0])
	}
	if page.Items[1].LocalID != "video:7" || page.Items[1].Duration != 12.5 || page.Items[1].MediaType != "video" {
		t.Fatalf("video mapping mismatch: %+v", page.Items[1])
	}
}

func TestGetFramesBase64Decoding(t *testing.T) {
	f1 := []byte{0xFF, 0xD8, 0xFF, 0xE0, 1, 2, 3, 0xFF, 0xD9}
	f2 := []byte{0xFF, 0xD8, 0xFF, 0xE0, 4, 5, 6, 0xFF, 0xD9}
	mc := &mockCaller{replies: map[string]any{
		"getFrames": map[string]any{
			"frames": []string{
				base64.StdEncoding.EncodeToString(f1),
				"data:image/jpeg;base64," + base64.RawStdEncoding.EncodeToString(f2),
			},
			"duration": 9.25,
		},
	}}
	lib := NewWithCaller(mc)
	frames, dur, err := lib.GetFrames(context.Background(), bridge.FramesRequest{
		LocalID: "video:7", MediaType: "video", MaxWidth: 512, Count: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	if dur != 9.25 || len(frames) != 2 {
		t.Fatalf("frames result mismatch: dur=%v n=%d", dur, len(frames))
	}
	if string(frames[0]) != string(f1) || string(frames[1]) != string(f2) {
		t.Fatalf("decoded frames mismatch: %x %x", frames[0], frames[1])
	}
	args := mc.calls[0].Args
	if mc.calls[0].Method != "getFrames" || args["localId"] != "video:7" ||
		args["mediaType"] != "video" || args["maxWidth"] != float64(512) || args["count"] != float64(4) {
		t.Fatalf("getFrames args mismatch: %+v", mc.calls[0])
	}

	// Invalid base64 must return a clear error.
	bad := &mockCaller{replies: map[string]any{
		"getFrames": map[string]any{"frames": []string{"!!!not-base64!!!"}, "duration": 1},
	}}
	if _, _, err := NewWithCaller(bad).GetFrames(context.Background(), bridge.FramesRequest{LocalID: "image:1"}); err == nil ||
		!strings.Contains(err.Error(), "frame 0") {
		t.Fatalf("expected base64 decode error, got %v", err)
	}
}

func TestTrashAssetsStatusesAndErrors(t *testing.T) {
	mc := &mockCaller{replies: map[string]any{
		"trashAssets": map[string]any{
			"outcomes": []map[string]any{
				{"localId": "image:1", "status": "confirmed_deleted"},
				{"localId": "image:2", "status": "cancelled"},
				{"localId": "video:3", "status": "failed", "error": "permission denied"},
				{"localId": "image:4", "status": "weird", "error": "unexpected"},
			},
		},
	}}
	lib := NewWithCaller(mc)
	outs, err := lib.TrashAssets(context.Background(), []string{"image:1", "image:2", "video:3", "image:4"})
	if err != nil {
		t.Fatal(err)
	}
	if len(outs) != 4 {
		t.Fatalf("outcomes=%d want 4", len(outs))
	}
	if outs[0].Status != bridge.TrashStatusConfirmedDeleted || outs[1].Status != bridge.TrashStatusCancelled ||
		outs[2].Status != bridge.TrashStatusFailed || outs[2].Error != "permission denied" {
		t.Fatalf("outcome mapping mismatch: %+v", outs)
	}
	if outs[3].Status != bridge.TrashStatusFailed || outs[3].Error != "unexpected" {
		t.Fatalf("unknown status should map to failed: %+v", outs[3])
	}
	rawIDs, ok := mc.calls[0].Args["localIds"].([]any)
	if !ok || len(rawIDs) != 4 || rawIDs[0] != "image:1" || rawIDs[3] != "image:4" {
		t.Fatalf("localIds args mismatch: %+v", mc.calls[0].Args)
	}
}

type customErr struct{ code string }

func (e *customErr) Error() string { return "native error: " + e.code }

func TestErrorPassThrough(t *testing.T) {
	ctx := context.Background()
	sentinel := &customErr{code: "NoPermission"}
	mc := &mockCaller{err: sentinel}
	lib := NewWithCaller(mc)

	if _, err := lib.RequestPermission(ctx); err != sentinel {
		t.Fatalf("RequestPermission error not passed through: %v", err)
	}
	if _, err := lib.ScanAssets(ctx, bridge.ScanRequest{}); err != sentinel {
		t.Fatalf("ScanAssets error not passed through: %v", err)
	}
	if _, _, err := lib.GetFrames(ctx, bridge.FramesRequest{LocalID: "x"}); err != sentinel {
		t.Fatalf("GetFrames error not passed through: %v", err)
	}
	if _, err := lib.TrashAssets(ctx, []string{"x"}); err != sentinel {
		t.Fatalf("TrashAssets error not passed through: %v", err)
	}
	if _, err := lib.ListAlbums(ctx); err != sentinel {
		t.Fatalf("ListAlbums error not passed through: %v", err)
	}
	if _, err := lib.StartMediaServer(ctx); err != sentinel {
		t.Fatalf("StartMediaServer error not passed through: %v", err)
	}
	if _, err := lib.DeviceInfo(ctx); err != sentinel {
		t.Fatalf("DeviceInfo error not passed through: %v", err)
	}
}

func TestStartMediaServerCallMapping(t *testing.T) {
	mc := &mockCaller{replies: map[string]any{
		"startMediaServer": map[string]any{
			"baseUrl": "http://127.0.0.1:43210", "token": "abc123",
		},
	}}
	lib := NewWithCaller(mc)
	got, err := lib.StartMediaServer(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got.BaseURL != "http://127.0.0.1:43210" || got.Token != "abc123" {
		t.Fatalf("startMediaServer result mismatch: %+v", got)
	}
	if len(mc.calls) != 1 || mc.calls[0].Method != "startMediaServer" {
		t.Fatalf("unexpected calls: %+v", mc.calls)
	}
	if _, ok := mc.calls[0].Args["forceRestart"]; ok {
		t.Fatalf("StartMediaServer should not pass forceRestart: %+v", mc.calls[0].Args)
	}
	restarted, err := lib.RestartMediaServer(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if restarted.BaseURL != "http://127.0.0.1:43210" || restarted.Token != "abc123" {
		t.Fatalf("restartMediaServer result mismatch: %+v", restarted)
	}
	if len(mc.calls) != 2 || mc.calls[1].Args["forceRestart"] != true {
		t.Fatalf("RestartMediaServer should pass forceRestart=true: %+v", mc.calls)
	}
	incomplete := &mockCaller{replies: map[string]any{"startMediaServer": map[string]any{"baseUrl": "", "token": "x"}}}
	if _, err := NewWithCaller(incomplete).StartMediaServer(context.Background()); err == nil {
		t.Fatal("incomplete endpoint should error")
	}
}

func TestListAlbumsAndScanAlbumsFilter(t *testing.T) {
	mc := &mockCaller{replies: map[string]any{
		"listAlbums": map[string]any{
			"albums": []map[string]any{
				{
					"name": "Camera", "count": 42, "coverLocalId": "image:9",
					"coverMediaType": "image", "latestTakenAt": int64(1700000900),
				},
				{
					"name": "Screenshots", "count": 5, "coverLocalId": "image:2",
					"coverMediaType": "image", "latestTakenAt": int64(1700000200),
				},
			},
		},
		"scanAssets": map[string]any{
			"items":   []map[string]any{},
			"hasMore": false,
		},
	}}
	lib := NewWithCaller(mc)
	albums, err := lib.ListAlbums(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(albums) != 2 || albums[0].Name != "Camera" || albums[0].Count != 42 || albums[0].CoverLocalID != "image:9" {
		t.Fatalf("albums mismatch: %+v", albums)
	}

	if _, err := lib.ScanAssets(context.Background(), bridge.ScanRequest{
		Offset: 0, Limit: 50, Albums: []string{"Camera", "Screenshots"},
	}); err != nil {
		t.Fatal(err)
	}
	if len(mc.calls) != 2 || mc.calls[1].Method != "scanAssets" {
		t.Fatalf("unexpected calls: %+v", mc.calls)
	}
	gotAlbums, ok := mc.calls[1].Args["albums"].([]any)
	if !ok || len(gotAlbums) != 2 || gotAlbums[0] != "Camera" || gotAlbums[1] != "Screenshots" {
		t.Fatalf("albums arg mismatch: %+v", mc.calls[1].Args)
	}
}

func TestGetDeviceInfoCallMapping(t *testing.T) {
	mc := &mockCaller{replies: map[string]any{
		"getDeviceInfo": map[string]any{
			"name": "OPPO PGBM10", "model": "PGBM10",
			"manufacturer": "OPPO", "platform": "android",
		},
	}}
	lib := NewWithCaller(mc)
	got, err := lib.DeviceInfo(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := bridge.NativeDeviceInfo{
		Name: "OPPO PGBM10", Model: "PGBM10",
		Manufacturer: "OPPO", Platform: "android",
	}
	if got != want {
		t.Fatalf("getDeviceInfo result mismatch: got=%+v want=%+v", got, want)
	}
	if len(mc.calls) != 1 || mc.calls[0].Method != "getDeviceInfo" || len(mc.calls[0].Args) != 0 {
		t.Fatalf("unexpected getDeviceInfo calls: %+v", mc.calls)
	}
}

func TestKeepAliveProviderMapping(t *testing.T) {
	ctx := context.Background()
	mc := &mockCaller{replies: map[string]any{
		"setKeepAlive": map[string]any{
			"keepAliveActive":            true,
			"keepAwakeActive":            true,
			"batteryOptimizationIgnored": true,
			"notificationGranted":        true,
		},
		"getKeepAliveState": map[string]any{
			"keepAliveActive":            false,
			"keepAwakeActive":            true,
			"batteryOptimizationIgnored": false,
			"notificationGranted":        true,
		},
		"requestIgnoreBatteryOptimizations": map[string]any{"ok": true},
	}}
	lib := NewWithCaller(mc)
	if _, ok := interface{}(lib).(bridge.KeepAliveProvider); !ok {
		t.Fatal("photolib.Library must implement bridge.KeepAliveProvider")
	}
	opts := bridge.KeepAliveOptions{Enabled: true, KeepAwake: true, Title: "T", Subtitle: "S"}
	st, err := lib.SetKeepAlive(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if !st.KeepAliveActive || !st.KeepAwakeActive || !st.BatteryOptimizationIgnored || !st.NotificationGranted {
		t.Fatalf("SetKeepAlive state mapping wrong: %+v", st)
	}
	if len(mc.calls) != 1 || mc.calls[0].Method != "setKeepAlive" {
		t.Fatalf("unexpected calls: %+v", mc.calls)
	}
	args := mc.calls[0].Args
	if args["enabled"] != true || args["keepAwake"] != true || args["title"] != "T" || args["subtitle"] != "S" {
		t.Fatalf("setKeepAlive args mismatch: %+v", args)
	}
	st, err = lib.GetKeepAliveState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.KeepAliveActive || !st.KeepAwakeActive || st.BatteryOptimizationIgnored || !st.NotificationGranted {
		t.Fatalf("GetKeepAliveState mapping wrong: %+v", st)
	}
	if len(mc.calls) != 2 || mc.calls[1].Method != "getKeepAliveState" {
		t.Fatalf("unexpected calls: %+v", mc.calls)
	}
	if err := lib.RequestIgnoreBatteryOptimizations(ctx); err != nil {
		t.Fatal(err)
	}
	if len(mc.calls) != 3 || mc.calls[2].Method != "requestIgnoreBatteryOptimizations" {
		t.Fatalf("unexpected calls: %+v", mc.calls)
	}
}

func TestKeepAliveErrorsPassThrough(t *testing.T) {
	sentinel := &customErr{code: "KeepAliveFailed"}
	mc := &mockCaller{err: sentinel}
	lib := NewWithCaller(mc)
	if _, err := lib.SetKeepAlive(context.Background(), bridge.KeepAliveOptions{Enabled: true}); err != sentinel {
		t.Fatalf("SetKeepAlive error not passed through: %v", err)
	}
	if _, err := lib.GetKeepAliveState(context.Background()); err != sentinel {
		t.Fatalf("GetKeepAliveState error not passed through: %v", err)
	}
	if err := lib.RequestIgnoreBatteryOptimizations(context.Background()); err != sentinel {
		t.Fatalf("RequestIgnoreBatteryOptimizations error not passed through: %v", err)
	}
}

func TestCheckNetworkPermissionAndOpenAppSettingsMapping(t *testing.T) {
	mc := &mockCaller{replies: map[string]any{
		"checkNetworkPermission": map[string]any{
			"status":             "local_network_denied",
			"cellularRestricted": false,
			"localNetworkDenied": true,
			"wifiConnected":      true,
			"pathSatisfied":      false,
			"detail":             "请在系统设置开启本地网络",
		},
		"openAppSettings": map[string]any{"ok": true},
	}}
	lib := NewWithCaller(mc)
	st, err := lib.CheckNetworkPermission(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if st.Status != "local_network_denied" || st.CellularRestricted || !st.LocalNetworkDenied ||
		!st.WifiConnected || st.PathSatisfied || st.Detail == "" {
		t.Fatalf("network permission mapping mismatch: %+v", st)
	}
	if len(mc.calls) != 1 || mc.calls[0].Method != "checkNetworkPermission" || mc.calls[0].Args["probe"] != true {
		t.Fatalf("unexpected check args: %+v", mc.calls)
	}
	if err := lib.OpenAppSettings(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(mc.calls) != 2 || mc.calls[1].Method != "openAppSettings" {
		t.Fatalf("unexpected open settings call: %+v", mc.calls)
	}

	// Errors from the native plugin are passed through.
	boom := errors.New("network probe failed")
	mcErr := &mockCaller{err: boom}
	if _, err := NewWithCaller(mcErr).CheckNetworkPermission(context.Background(), false); !errors.Is(err, boom) {
		t.Fatalf("check error not passed through: %v", err)
	}
	if err := NewWithCaller(mcErr).OpenAppSettings(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("open settings error not passed through: %v", err)
	}
}

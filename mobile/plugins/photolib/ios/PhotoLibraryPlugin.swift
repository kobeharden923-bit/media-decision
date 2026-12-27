import Foundation
import UIKit
import Photos
import AVFoundation
import CoreGraphics
import Darwin
import CoreTelephony
import Network
import WebKit

final class PhotoLibraryPlugin: MyGoPlugin {
    private let mediaServerLock = NSLock()
    private var mediaServerSocket: Int32 = -1
    private var mediaServerPort: UInt16 = 0
    private var mediaStreamToken: String = ""
    private var mediaServerAlive: Bool = false
    private let mediaStreamQueue = DispatchQueue(label: "dev.mygo.photolib.media-stream", attributes: .concurrent)

    private let keepAliveLock = NSLock()
    private var keepAliveEnabled = false
    private var keepAwakeEnabled = false
    private var audioKeepAliveActive = false
    private var keepAwakeActive = false
    private var audioPlayer: AVAudioPlayer?
    private var silentWavData: Data?
    private var backgroundTaskID: UIBackgroundTaskIdentifier = .invalid
    private var keepAliveObservers: [NSObjectProtocol] = []

    private let cellularData = CTCellularData()
    private let networkMonitor = NWPathMonitor()
    private let networkMonitorQueue = DispatchQueue(label: "dev.mygo.photolib.network-monitor")
    private let networkProbeQueue = DispatchQueue(label: "dev.mygo.photolib.network-probe")
    private let networkLock = NSLock()
    private let hostWebViewLock = NSLock()
    private var hostWebViewConfigured = false
    private var cellularRestricted = false
    private var cellularObserved = false
    private var pathObserved = false
    private var pathSatisfied = false
    private var pathWifi = false
    private var pathLocalNetworkDenied = false
    private var lastProbeBlocked = false
    private var lastNetworkSignature = ""

    init() {
        self.registerKeepAliveObservers()
        self.startNetworkMonitoring()
        DispatchQueue.main.asyncAfter(deadline: .now() + 0.35) { [weak self] in
            self?.configureHostWebView()
        }
    }

    deinit {
        let center = NotificationCenter.default
        for observer in keepAliveObservers {
            center.removeObserver(observer)
        }
        keepAliveObservers.removeAll()
        self.cellularData.cellularDataRestrictionDidUpdateNotifier = nil
        self.networkMonitor.cancel()
        audioPlayer?.stop()
        audioPlayer = nil
        let task = backgroundTaskID
        backgroundTaskID = .invalid
        if task != .invalid {
            UIApplication.shared.endBackgroundTask(task)
        }
        if Thread.isMainThread {
            UIApplication.shared.isIdleTimerDisabled = false
        } else {
            DispatchQueue.main.async {
                UIApplication.shared.isIdleTimerDisabled = false
            }
        }
    }

    // MARK: - Argument helpers

    private func intValue(_ args: [String: Any], _ key: String, _ fallback: Int = 0) -> Int {
        if let n = args[key] as? NSNumber { return n.intValue }
        if let i = args[key] as? Int { return i }
        return fallback
    }

    private func int64Value(_ args: [String: Any], _ key: String, _ fallback: Int64 = 0) -> Int64 {
        if let n = args[key] as? NSNumber { return n.int64Value }
        if let i = args[key] as? Int64 { return i }
        if let i = args[key] as? Int { return Int64(i) }
        return fallback
    }

    // MARK: - Plugin entry

    func call(_ method: String, _ args: [String: Any], _ reply: @escaping PluginReply) {
        self.configureHostWebView()
        switch method {
        case "requestPermission":
            requestPermission(reply)
        case "getDeviceInfo":
            getDeviceInfo(reply)
        case "listAlbums":
            listAlbums(reply)
        case "scanAssets":
            scanAssets(args, reply)
        case "getFrames":
            getFrames(args, reply)
        case "startMediaServer":
            startMediaServer(args, reply)
        case "trashAssets":
            trashAssets(args, reply)
        case "setKeepAlive":
            setKeepAlive(args, reply)
        case "getKeepAliveState":
            getKeepAliveState(reply)
        case "requestIgnoreBatteryOptimizations":
            reply(.success(["ok": true, "supported": false]))
        case "checkNetworkPermission":
            checkNetworkPermission(args, reply)
        case "openAppSettings":
            openAppSettings(reply)
        default:
            reply(.failure(PluginFailure("NoMethod", method)))
        }
    }

    // MARK: - Network permission detection & settings

    // MARK: - Host WKWebView safe-area / bounce configuration

    private func collectWebViews(in view: UIView, into out: inout [WKWebView]) {
        if let webView = view as? WKWebView {
            out.append(webView)
        }
        for sub in view.subviews {
            self.collectWebViews(in: sub, into: &out)
        }
    }

    private func applyHostWebViewConfiguration() {
        self.hostWebViewLock.lock()
        let done = self.hostWebViewConfigured
        self.hostWebViewLock.unlock()
        if done {
            return
        }
        guard let window = PluginHost.window else { return }
        var webViews: [WKWebView] = []
        self.collectWebViews(in: window, into: &webViews)
        if webViews.isEmpty {
            return
        }
        for webView in webViews {
            let scroll = webView.scrollView
            scroll.contentInsetAdjustmentBehavior = .never
            scroll.bounces = false
            scroll.alwaysBounceVertical = false
            scroll.alwaysBounceHorizontal = false
        }
        self.hostWebViewLock.lock()
        self.hostWebViewConfigured = true
        self.hostWebViewLock.unlock()
    }

    // Idempotently configures the host WKWebView's scroll view to stop WebKit
    // from adding its own safe-area insets/bounces on top of CSS env().
    private func configureHostWebView() {
        self.hostWebViewLock.lock()
        let done = self.hostWebViewConfigured
        self.hostWebViewLock.unlock()
        if done {
            return
        }
        if Thread.isMainThread {
            self.applyHostWebViewConfiguration()
        } else {
            DispatchQueue.main.async { [weak self] in
                self?.applyHostWebViewConfiguration()
            }
        }
    }

    private func startNetworkMonitoring() {
        self.cellularData.cellularDataRestrictionDidUpdateNotifier = { [weak self] state in
            guard let self = self else { return }
            switch state {
            case .restricted:
                self.updateCellularRestriction(restricted: true, observed: true)
            case .notRestricted:
                self.updateCellularRestriction(restricted: false, observed: true)
            case .restrictedStateUnknown:
                self.updateCellularRestriction(restricted: false, observed: false)
            @unknown default:
                self.updateCellularRestriction(restricted: false, observed: false)
            }
        }
        self.networkMonitor.pathUpdateHandler = { [weak self] path in
            guard let self = self else { return }
            let satisfied = path.status == .satisfied
            let wifi = path.usesInterfaceType(.wifi)
            var localDenied = false
            if #available(iOS 14.2, *) {
                localDenied = path.unsatisfiedReason == .localNetworkDenied
            }
            self.networkLock.lock()
            self.pathObserved = true
            self.pathSatisfied = satisfied
            self.pathWifi = wifi
            self.pathLocalNetworkDenied = localDenied
            self.networkLock.unlock()
            self.emitNetworkPermissionIfChanged()
        }
        self.networkMonitor.start(queue: self.networkMonitorQueue)
    }

    private func updateCellularRestriction(restricted: Bool, observed: Bool) {
        self.networkLock.lock()
        self.cellularRestricted = restricted
        self.cellularObserved = observed
        self.networkLock.unlock()
        self.emitNetworkPermissionIfChanged()
    }

    private func refreshCellularRestrictionFromSystem() {
        let state = self.cellularData.restrictedState
        switch state {
        case .restricted:
            self.updateCellularRestriction(restricted: true, observed: true)
        case .notRestricted:
            self.updateCellularRestriction(restricted: false, observed: true)
        case .restrictedStateUnknown:
            break
        @unknown default:
            break
        }
    }

    private func networkPermissionDictionary() -> [String: Any] {
        self.networkLock.lock()
        let restricted = self.cellularRestricted
        let denied = self.pathLocalNetworkDenied
        let probeBlocked = self.lastProbeBlocked
        let wifi = self.pathWifi
        let satisfied = self.pathSatisfied
        let pathSeen = self.pathObserved
        let cellularSeen = self.cellularObserved
        self.networkLock.unlock()

        var status = "unknown"
        var detail = ""
        if restricted && (!satisfied || !wifi || probeBlocked) {
            status = "wireless_restricted"
            detail = "请前往系统设置 → 无线数据，选择「无线局域网」或「无线局域网与蜂窝数据」，并确认开启「本地网络」"
        } else if denied || (probeBlocked && satisfied && wifi) {
            status = "local_network_denied"
            detail = "请在系统设置中开启「本地网络」权限（国行机请同时确认无线数据已选「无线局域网」）"
        } else if !pathSeen && !cellularSeen {
            status = "unknown"
            detail = "正在检测网络权限状态"
        } else if !satisfied || !wifi {
            status = "no_wifi"
            detail = "当前未连接 Wi-Fi，请连接到与 Mac Hub 同一局域网的 WLAN"
        } else {
            status = "ok"
            detail = ""
        }
        return [
            "status": status,
            "cellularRestricted": restricted,
            "localNetworkDenied": denied || (probeBlocked && satisfied && wifi),
            "wifiConnected": wifi,
            "pathSatisfied": satisfied,
            "detail": detail,
        ]
    }

    private func emitNetworkPermissionIfChanged() {
        let dict = self.networkPermissionDictionary()
        let signature = [
            String(describing: dict["status"] ?? ""),
            String(describing: dict["cellularRestricted"] ?? ""),
            String(describing: dict["localNetworkDenied"] ?? ""),
            String(describing: dict["wifiConnected"] ?? ""),
            String(describing: dict["pathSatisfied"] ?? ""),
        ].joined(separator: "|")
        self.networkLock.lock()
        let previous = self.lastNetworkSignature
        if previous.isEmpty {
            self.lastNetworkSignature = signature
            self.networkLock.unlock()
            return
        }
        if previous == signature {
            self.networkLock.unlock()
            return
        }
        self.lastNetworkSignature = signature
        self.networkLock.unlock()
        PluginHost.emit("photolib", "networkPermissionChanged", dict)
    }

    // Sends a minimal mDNS query to the link-local multicast address
    // 224.0.0.251:5353. It never resolves or contacts any external host and is
    // only used to trigger the system wireless-data / local-network prompts.
    private func performLocalNetworkProbe() {
        let fd = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP)
        guard fd >= 0 else { return }
        var addr = sockaddr_in()
        addr.sin_len = UInt8(MemoryLayout<sockaddr_in>.size)
        addr.sin_family = sa_family_t(AF_INET)
        addr.sin_port = in_port_t(5353).bigEndian
        addr.sin_addr = in_addr(s_addr: inet_addr("224.0.0.251"))
        let query: [UInt8] = [
            0x00, 0x00, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00,
            0x00, 0x00, 0x00, 0x00,
            0x09, 0x5f, 0x73, 0x65, 0x72, 0x76, 0x69, 0x63, 0x65, 0x73,
            0x07, 0x5f, 0x64, 0x6e, 0x73, 0x2d, 0x73, 0x64,
            0x04, 0x5f, 0x75, 0x64, 0x70,
            0x05, 0x6c, 0x6f, 0x63, 0x61, 0x6c,
            0x00,
            0x00, 0x0c, 0x00, 0x01,
        ]
        var blocked = false
        query.withUnsafeBytes { raw in
            guard let base = raw.baseAddress else { return }
            let sent = withUnsafePointer(to: &addr) { ptr in
                ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) { sa in
                    sendto(fd, base, query.count, 0, sa, socklen_t(MemoryLayout<sockaddr_in>.size))
                }
            }
            if sent < 0 {
                let err = errno
                if err == EPERM || err == EACCES || err == ENETDOWN || err == ENETUNREACH || err == EHOSTUNREACH {
                    blocked = true
                }
            }
        }
        close(fd)
        self.networkLock.lock()
        self.lastProbeBlocked = blocked
        self.networkLock.unlock()
    }

    private func checkNetworkPermission(_ args: [String: Any], _ reply: @escaping PluginReply) {
        let probe = (args["probe"] as? Bool) ?? ((args["probe"] as? NSNumber)?.boolValue ?? false)
        self.refreshCellularRestrictionFromSystem()
        self.networkLock.lock()
        let wasBlocked = self.lastProbeBlocked
        self.networkLock.unlock()
        if !probe && !wasBlocked {
            reply(.success(self.networkPermissionDictionary()))
            return
        }
        self.networkProbeQueue.async { [weak self] in
            guard let self = self else { return }
            self.performLocalNetworkProbe()
            Thread.sleep(forTimeInterval: probe ? 0.30 : 0.12)
            self.refreshCellularRestrictionFromSystem()
            let state = self.networkPermissionDictionary()
            reply(.success(state))
        }
    }

    private func openAppSettings(_ reply: @escaping PluginReply) {
        let open = {
            guard let url = URL(string: UIApplication.openSettingsURLString) else {
                reply(.failure(PluginFailure("OpenSettingsFailed", "invalid settings URL")))
                return
            }
            UIApplication.shared.open(url, options: [:]) { success in
                if success {
                    reply(.success(["ok": true]))
                } else {
                    reply(.failure(PluginFailure("OpenSettingsFailed", "无法打开系统设置")))
                }
            }
        }
        if Thread.isMainThread {
            open()
        } else {
            DispatchQueue.main.async(execute: open)
        }
    }

    // MARK: - Background keep-alive & screen awake

    private func runOnMain(_ block: @escaping () -> Void) {
        if Thread.isMainThread {
            block()
        } else {
            DispatchQueue.main.sync(execute: block)
        }
    }

    private func registerKeepAliveObservers() {
        let center = NotificationCenter.default
        keepAliveObservers.append(center.addObserver(
            forName: UIApplication.didEnterBackgroundNotification,
            object: nil,
            queue: .main
        ) { [weak self] _ in
            self?.handleDidEnterBackground()
        })
        keepAliveObservers.append(center.addObserver(
            forName: UIApplication.willEnterForegroundNotification,
            object: nil,
            queue: .main
        ) { [weak self] _ in
            self?.handleWillEnterForeground()
        })
        keepAliveObservers.append(center.addObserver(
            forName: AVAudioSession.interruptionNotification,
            object: nil,
            queue: .main
        ) { [weak self] note in
            self?.handleAudioInterruption(note)
        })
        keepAliveObservers.append(center.addObserver(
            forName: AVAudioSession.mediaServicesWereResetNotification,
            object: nil,
            queue: .main
        ) { [weak self] _ in
            self?.handleMediaServicesReset()
        })
    }

    private func makeSilentWavData() -> Data {
        let sampleRate: UInt32 = 8000
        let channels: UInt16 = 1
        let bitsPerSample: UInt16 = 16
        let blockAlign: UInt16 = channels * (bitsPerSample / 8)
        let byteRate: UInt32 = sampleRate * UInt32(channels) * UInt32(bitsPerSample / 8)
        let dataSize: UInt32 = byteRate * 1
        var data = Data()
        func appendAscii(_ text: String) {
            if let bytes = text.data(using: .ascii) {
                data.append(bytes)
            }
        }
        func appendUInt16(_ value: UInt16) {
            var le = value.littleEndian
            withUnsafeBytes(of: &le) { raw in
                data.append(contentsOf: raw)
            }
        }
        func appendUInt32(_ value: UInt32) {
            var le = value.littleEndian
            withUnsafeBytes(of: &le) { raw in
                data.append(contentsOf: raw)
            }
        }
        appendAscii("RIFF")
        appendUInt32(36 + dataSize)
        appendAscii("WAVE")
        appendAscii("fmt ")
        appendUInt32(16)
        appendUInt16(1)
        appendUInt16(channels)
        appendUInt32(sampleRate)
        appendUInt32(byteRate)
        appendUInt16(blockAlign)
        appendUInt16(bitsPerSample)
        appendAscii("data")
        appendUInt32(dataSize)
        data.append(Data(count: Int(dataSize)))
        return data
    }

    private func startSilentAudio() {
        if let existing = audioPlayer, existing.isPlaying {
            keepAliveLock.lock()
            audioKeepAliveActive = true
            keepAliveLock.unlock()
            return
        }
        do {
            let session = AVAudioSession.sharedInstance()
            try session.setCategory(.playback, mode: .default, options: [.mixWithOthers])
            try session.setActive(true)
            if silentWavData == nil {
                silentWavData = makeSilentWavData()
            }
            guard let wav = silentWavData else {
                keepAliveLock.lock()
                audioKeepAliveActive = false
                keepAliveLock.unlock()
                return
            }
            let player = try AVAudioPlayer(data: wav)
            player.numberOfLoops = -1
            player.volume = 0.0
            player.prepareToPlay()
            let started = player.play()
            audioPlayer = started ? player : nil
            keepAliveLock.lock()
            audioKeepAliveActive = started
            keepAliveLock.unlock()
        } catch {
            audioPlayer = nil
            keepAliveLock.lock()
            audioKeepAliveActive = false
            keepAliveLock.unlock()
        }
    }

    private func stopSilentAudio() {
        keepAliveLock.lock()
        let wasActive = audioKeepAliveActive || audioPlayer != nil
        audioKeepAliveActive = false
        keepAliveLock.unlock()
        audioPlayer?.stop()
        audioPlayer = nil
        if wasActive {
            try? AVAudioSession.sharedInstance().setActive(false, options: .notifyOthersOnDeactivation)
        }
    }

    private func applyKeepAwakeState() {
        keepAliveLock.lock()
        let desired = keepAwakeEnabled
        keepAliveLock.unlock()
        UIApplication.shared.isIdleTimerDisabled = desired
        keepAliveLock.lock()
        keepAwakeActive = desired
        keepAliveLock.unlock()
    }

    private func keepAliveStateDictionary() -> [String: Any] {
        keepAliveLock.lock()
        let alive = audioKeepAliveActive
        let awake = keepAwakeActive
        keepAliveLock.unlock()
        return [
            "keepAliveActive": alive,
            "keepAwakeActive": awake,
            "batteryOptimizationIgnored": false,
            "notificationGranted": true,
        ]
    }

    private func setKeepAlive(_ args: [String: Any], _ reply: @escaping PluginReply) {
        let enabled = (args["enabled"] as? Bool) ?? ((args["enabled"] as? NSNumber)?.boolValue ?? false)
        let keepAwake = (args["keepAwake"] as? Bool) ?? ((args["keepAwake"] as? NSNumber)?.boolValue ?? false)
        keepAliveLock.lock()
        keepAliveEnabled = enabled
        keepAwakeEnabled = keepAwake
        keepAliveLock.unlock()
        runOnMain {
            self.applyKeepAwakeState()
            if enabled {
                self.startSilentAudio()
            } else {
                self.stopSilentAudio()
            }
        }
        reply(.success(self.keepAliveStateDictionary()))
    }

    private func getKeepAliveState(_ reply: @escaping PluginReply) {
        reply(.success(self.keepAliveStateDictionary()))
    }

    private func handleAudioInterruption(_ note: Notification) {
        guard let info = note.userInfo,
              let rawValue = info[AVAudioSessionInterruptionTypeKey] else {
            return
        }
        let raw: UInt
        if let v = rawValue as? UInt {
            raw = v
        } else if let n = rawValue as? NSNumber {
            raw = n.uintValue
        } else {
            return
        }
        guard let type = AVAudioSession.InterruptionType(rawValue: raw), type == .ended else {
            return
        }
        keepAliveLock.lock()
        let enabled = keepAliveEnabled
        keepAliveLock.unlock()
        if enabled {
            startSilentAudio()
        }
    }

    private func handleMediaServicesReset() {
        keepAliveLock.lock()
        let enabled = keepAliveEnabled
        keepAliveLock.unlock()
        if enabled {
            audioPlayer = nil
            startSilentAudio()
        }
    }

    private func beginBackgroundRenewal() {
        if backgroundTaskID != .invalid {
            return
        }
        backgroundTaskID = UIApplication.shared.beginBackgroundTask(withName: "DecisionStudioBackgroundSync") { [weak self] in
            self?.endBackgroundRenewal()
        }
    }

    private func endBackgroundRenewal() {
        let task = backgroundTaskID
        backgroundTaskID = .invalid
        if task != .invalid {
            UIApplication.shared.endBackgroundTask(task)
        }
    }

    private func handleDidEnterBackground() {
        beginBackgroundRenewal()
    }

    private func handleWillEnterForeground() {
        self.configureHostWebView()
        endBackgroundRenewal()
        keepAliveLock.lock()
        let enabled = keepAliveEnabled
        keepAliveLock.unlock()
        if enabled {
            if audioPlayer == nil || !(audioPlayer?.isPlaying ?? false) {
                startSilentAudio()
            }
        }
        applyKeepAwakeState()
    }

    // MARK: - Permission

    private func requestPermission(_ reply: @escaping PluginReply) {
        PHPhotoLibrary.requestAuthorization(for: .readWrite) { status in
            let mapped: String
            switch status {
            case .authorized: mapped = "authorized"
            case .limited: mapped = "limited"
            default: mapped = "denied"
            }
            reply(.success(["status": mapped]))
        }
    }

    // MARK: - Device info

    private func getDeviceInfo(_ reply: @escaping PluginReply) {
        reply(.success([
            "name": UIDevice.current.name,
            "model": UIDevice.current.model,
            "manufacturer": "Apple",
            "platform": "ios",
        ]))
    }

    // MARK: - Albums & metadata

    private func listAlbums(_ reply: @escaping PluginReply) {
        DispatchQueue.global(qos: .userInitiated).async {
            let mediaPredicate = NSPredicate(
                format: "mediaType == %d || mediaType == %d",
                PHAssetMediaType.image.rawValue,
                PHAssetMediaType.video.rawValue
            )
            let countOpts = PHFetchOptions()
            countOpts.predicate = mediaPredicate

            let latestOpts = PHFetchOptions()
            latestOpts.predicate = mediaPredicate
            latestOpts.sortDescriptors = [NSSortDescriptor(key: "creationDate", ascending: false)]
            latestOpts.fetchLimit = 1

            var byName: [String: (count: Int, coverId: String, coverType: String, latest: Int64)] = [:]
            let types: [PHAssetCollectionType] = [.album, .smartAlbum]
            for cType in types {
                let collections = PHAssetCollection.fetchAssetCollections(with: cType, subtype: .any, options: nil)
                collections.enumerateObjects { col, _, _ in
                    if col.assetCollectionSubtype == .smartAlbumAllHidden { return }
                    guard let title = col.localizedTitle, !title.isEmpty else { return }
                    let assets = PHAsset.fetchAssets(in: col, options: countOpts)
                    if assets.count == 0 { return }
                    let latestFetch = PHAsset.fetchAssets(in: col, options: latestOpts)
                    guard let cover = latestFetch.firstObject else { return }
                    let latestAt = cover.creationDate.map { Int64($0.timeIntervalSince1970) } ?? 0
                    let coverType = cover.mediaType == .video ? "video" : "image"
                    if let prev = byName[title], prev.count >= assets.count {
                        return
                    }
                    byName[title] = (assets.count, cover.localIdentifier, coverType, latestAt)
                }
            }
            let sorted = byName.sorted { a, b in
                if a.value.count != b.value.count { return a.value.count > b.value.count }
                if a.value.latest != b.value.latest { return a.value.latest > b.value.latest }
                return a.key < b.key
            }
            var list: [[String: Any]] = []
            for (name, v) in sorted {
                list.append([
                    "name": name,
                    "count": v.count,
                    "coverLocalId": v.coverId,
                    "coverMediaType": v.coverType,
                    "latestTakenAt": v.latest,
                ])
            }
            reply(.success(["albums": list]))
        }
    }

    private func scanAssets(_ args: [String: Any], _ reply: @escaping PluginReply) {
        let since = int64Value(args, "sinceTimestamp")
        let offset = max(0, intValue(args, "offset"))
        let requestedLimit = intValue(args, "limit")
        let albumList = args["albums"] as? [String]
        let albumFilter = (albumList != nil && !albumList!.isEmpty) ? Set(albumList!) : nil

        DispatchQueue.global(qos: .userInitiated).async {
            let options = PHFetchOptions()
            options.sortDescriptors = [NSSortDescriptor(key: "creationDate", ascending: false)]
            if since > 0 {
                options.predicate = NSPredicate(
                    format: "creationDate >= %@",
                    NSDate(timeIntervalSince1970: TimeInterval(since))
                )
            }
            let images = PHAsset.fetchAssets(with: .image, options: options)
            let videos = PHAsset.fetchAssets(with: .video, options: options)
            let total = images.count + videos.count

            // Each media type is already sorted newest first. Without an album
            // filter, keeping the top (offset + limit + 1) from each is enough.
            let perFetch: Int
            if requestedLimit > 0 && albumFilter == nil {
                let needed = offset + requestedLimit
                perFetch = needed < Int.max - 1 ? needed + 1 : needed
            } else {
                perFetch = Int.max
            }
            var merged: [PHAsset] = []
            for fetch in [images, videos] {
                let n = min(fetch.count, perFetch)
                var i = 0
                while i < n {
                    merged.append(fetch.object(at: i))
                    i += 1
                }
            }
            merged.sort { a, b in
                let da = a.creationDate ?? Date.distantPast
                let db = b.creationDate ?? Date.distantPast
                if da != db { return da > db }
                return a.localIdentifier < b.localIdentifier
            }

            if let filter = albumFilter {
                var items: [[String: Any]] = []
                var matched = 0
                var hasMore = false
                for asset in merged {
                    let alb = self.albumName(for: asset)
                    if !filter.contains(alb) {
                        continue
                    }
                    if matched >= offset && (requestedLimit <= 0 || items.count < requestedLimit) {
                        items.append(self.assetDictionary(asset))
                        matched += 1
                    } else if matched >= offset && requestedLimit > 0 {
                        hasMore = true
                        break
                    } else {
                        matched += 1
                    }
                }
                reply(.success(["items": items, "hasMore": hasMore]))
                return
            }

            let start = min(offset, merged.count)
            let end: Int
            if requestedLimit > 0 {
                end = min(merged.count, start + requestedLimit)
            } else {
                end = merged.count
            }
            var items: [[String: Any]] = []
            if start < end {
                var idx = start
                while idx < end {
                    items.append(self.assetDictionary(merged[idx]))
                    idx += 1
                }
            }
            let hasMore: Bool
            if requestedLimit > 0 {
                hasMore = offset < total && total - offset > requestedLimit
            } else {
                hasMore = false
            }
            reply(.success(["items": items, "hasMore": hasMore]))
        }
    }

    private func assetDictionary(_ asset: PHAsset) -> [String: Any] {
        let mediaType = asset.mediaType == .video ? "video" : "image"
        let resources = PHAssetResource.assetResources(for: asset)
        let preferred: PHAssetResourceType = asset.mediaType == .video ? .video : .photo
        let resource = resources.first(where: { $0.type == preferred }) ?? resources.first
        let filename = resource?.originalFilename ?? ""
        var size: Int64 = 0
        if let r = resource, r.responds(to: NSSelectorFromString("fileSize")),
           let number = r.value(forKey: "fileSize") as? NSNumber {
            size = number.int64Value
        }
        let takenAt: Int64
        if let date = asset.creationDate {
            takenAt = Int64(date.timeIntervalSince1970)
        } else {
            takenAt = 0
        }
        return [
            "localId": asset.localIdentifier,
            "filename": filename,
            "albumName": albumName(for: asset),
            "mediaType": mediaType,
            "size": size,
            "takenAt": takenAt,
            "width": asset.pixelWidth,
            "height": asset.pixelHeight,
            "duration": asset.duration,
        ]
    }

    private func albumName(for asset: PHAsset) -> String {
        let albums = PHAssetCollection.fetchAssetCollectionsContaining(asset, with: .album, options: nil)
        if let collection = albums.firstObject, let title = collection.localizedTitle, !title.isEmpty {
            return title
        }
        let smart = PHAssetCollection.fetchAssetCollectionsContaining(asset, with: .smartAlbum, options: nil)
        if let collection = smart.firstObject, let title = collection.localizedTitle {
            return title
        }
        return ""
    }

    // MARK: - Preview frames (never downloads iCloud originals)

    private func getFrames(_ args: [String: Any], _ reply: @escaping PluginReply) {
        let localID = args["localId"] as? String ?? ""
        let mediaType = args["mediaType"] as? String ?? ""
        let maxWidth = max(64, intValue(args, "maxWidth", 512))
        let count = min(6, max(1, intValue(args, "count", 4)))

        let fetch = PHAsset.fetchAssets(withLocalIdentifiers: [localID], options: nil)
        guard let asset = fetch.firstObject else {
            reply(.failure(PluginFailure("NotFound", "asset not found: \(localID)")))
            return
        }
        let isVideo = asset.mediaType == .video || mediaType == "video"
        if !isVideo {
            imageFrames(asset: asset, maxWidth: maxWidth, reply: reply)
        } else {
            videoFrames(asset: asset, maxWidth: maxWidth, count: count, reply: reply)
        }
    }

    private func imageFrames(asset: PHAsset, maxWidth: Int, reply: @escaping PluginReply) {
        // A synchronous request runs off the main thread and returns the best
        // locally available thumbnail in one callback. Never trigger an iCloud
        // download, and never leave Go hanging by skipping a degraded result.
        DispatchQueue.global(qos: .userInitiated).async {
            let options = PHImageRequestOptions()
            options.isNetworkAccessAllowed = false
            options.deliveryMode = .highQualityFormat
            options.resizeMode = .fast
            options.version = .current
            options.isSynchronous = true
            let target = CGSize(width: maxWidth, height: maxWidth)
            var delivered = false
            PHImageManager.default().requestImage(
                for: asset,
                targetSize: target,
                contentMode: .aspectFit,
                options: options
            ) { image, info in
                if delivered { return }
                delivered = true
                guard let image = image else {
                    let err = info?[PHImageErrorKey] as? NSError
                    reply(.failure(PluginFailure("FrameFailed", err?.localizedDescription ?? "image unavailable locally")))
                    return
                }
                guard let data = image.jpegData(compressionQuality: 0.78) else {
                    reply(.failure(PluginFailure("FrameFailed", "jpeg encode failed")))
                    return
                }
                reply(.success([
                    "frames": [data.base64EncodedString()],
                    "duration": asset.duration,
                ]))
            }
            if !delivered {
                reply(.failure(PluginFailure("FrameFailed", "image unavailable locally")))
            }
        }
    }

    private func videoFrames(asset: PHAsset, maxWidth: Int, count: Int, reply: @escaping PluginReply) {
        let options = PHVideoRequestOptions()
        options.isNetworkAccessAllowed = false
        options.deliveryMode = .automatic
        options.version = .current
        PHImageManager.default().requestAVAsset(forVideo: asset, options: options) { avAsset, _, info in
            guard let avAsset = avAsset else {
                let err = info?[PHImageErrorKey] as? NSError
                reply(.failure(PluginFailure("FrameFailed", err?.localizedDescription ?? "video unavailable locally")))
                return
            }
            DispatchQueue.global(qos: .userInitiated).async {
                self.extractVideoFrames(asset: asset, avAsset: avAsset, maxWidth: maxWidth, count: count, reply: reply)
            }
        }
    }

    private func extractVideoFrames(asset: PHAsset, avAsset: AVAsset, maxWidth: Int, count: Int, reply: @escaping PluginReply) {
        let seconds = CMTimeGetSeconds(avAsset.duration)
        let duration = seconds.isFinite && seconds > 0 ? seconds : asset.duration
        guard duration > 0, count > 0 else {
            reply(.failure(PluginFailure("FrameFailed", "video has no duration")))
            return
        }
        let generator = AVAssetImageGenerator(asset: avAsset)
        generator.appliesPreferredTrackTransform = true
        generator.maximumSize = CGSize(width: maxWidth, height: maxWidth)
        var frames: [String] = []
        for i in 0..<count {
            let at = duration * (Double(i) + 0.5) / Double(count)
            let time = CMTime(seconds: at, preferredTimescale: 600)
            do {
                let cgImage = try generator.copyCGImage(at: time, actualTime: nil)
                let image = UIImage(cgImage: cgImage)
                guard let data = image.jpegData(compressionQuality: 0.78) else {
                    reply(.failure(PluginFailure("FrameFailed", "jpeg encode failed")))
                    return
                }
                frames.append(data.base64EncodedString())
            } catch {
                reply(.failure(PluginFailure("FrameFailed", error.localizedDescription)))
                return
            }
        }
        reply(.success(["frames": frames, "duration": duration]))
    }

    // MARK: - Local loopback original media streaming server

    private func randomHexToken(byteCount: Int = 16) -> String {
        var rng = SystemRandomNumberGenerator()
        return (0..<byteCount).map { _ in
            String(format: "%02x", UInt8.random(in: 0...255, using: &rng))
        }.joined()
    }

    private func mediaMimeType(filename: String, mediaType: String) -> String {
        let ext = (filename as NSString).pathExtension.lowercased()
        switch ext {
        case "mp4", "m4v": return "video/mp4"
        case "mov": return "video/quicktime"
        case "webm": return "video/webm"
        case "mkv": return "video/x-matroska"
        case "avi": return "video/x-msvideo"
        case "3gp": return "video/3gpp"
        case "jpg", "jpeg": return "image/jpeg"
        case "png": return "image/png"
        case "webp": return "image/webp"
        case "heic": return "image/heic"
        case "heif": return "image/heif"
        default: return mediaType == "video" ? "video/mp4" : "image/jpeg"
        }
    }

    private func resourceFileSize(_ resource: PHAssetResource) -> Int64 {
        if resource.responds(to: NSSelectorFromString("fileSize")),
           let number = resource.value(forKey: "fileSize") as? NSNumber {
            return number.int64Value
        }
        return 0
    }

    private func sendAll(_ fd: Int32, _ data: Data) -> Bool {
        if data.isEmpty { return true }
        return data.withUnsafeBytes { raw -> Bool in
            guard let base = raw.bindMemory(to: UInt8.self).baseAddress else { return false }
            var sent = 0
            while sent < data.count {
                let n = send(fd, base.advanced(by: sent), data.count - sent, 0)
                if n <= 0 { return false }
                sent += n
            }
            return true
        }
    }

    private func sendString(_ fd: Int32, _ text: String) -> Bool {
        guard let data = text.data(using: .utf8) else { return false }
        return sendAll(fd, data)
    }

    private func sendEmptyError(_ fd: Int32, _ status: Int, _ reason: String) {
        let body = reason
        let response = "HTTP/1.1 \(status) \(reason)\r\nAccess-Control-Allow-Origin: *\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Length: \(body.utf8.count)\r\nConnection: close\r\n\r\n\(body)"
        _ = sendString(fd, response)
    }

    private func sendRangeNotSatisfiable(_ fd: Int32, totalSize: Int64) {
        let response = "HTTP/1.1 416 Range Not Satisfiable\r\nAccess-Control-Allow-Origin: *\r\nContent-Range: bytes */\(totalSize)\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"
        _ = sendString(fd, response)
    }

    private func mimeTypeForUTI(_ uti: String?, filename: String, mediaType: String) -> String {
        let u = (uti ?? "").lowercased()
        switch u {
        case "public.heic", "public.heif", "public.heic.sequence", "public.heif.sequence":
            return "image/heic"
        case "public.png":
            return "image/png"
        case "public.jpeg", "public.jpg":
            return "image/jpeg"
        case "public.tiff":
            return "image/tiff"
        case "com.compuserve.gif":
            return "image/gif"
        case "org.webmproject.webp", "public.webp":
            return "image/webp"
        default:
            return mediaMimeType(filename: filename, mediaType: mediaType)
        }
    }

    private func sendImageDataResponse(_ fd: Int32, data: Data, mime: String, rangeHeader: String, method: String) {
        let total = Int64(data.count)
        if total <= 0 {
            sendEmptyError(fd, 502, "Bad Gateway")
            return
        }
        let range = parseSwiftRangeHeader(rangeHeader, totalSize: total)
        if !rangeHeader.isEmpty && range == nil {
            sendRangeNotSatisfiable(fd, totalSize: total)
            return
        }
        let start = range?.0 ?? 0
        let end = range?.1 ?? (total - 1)
        let contentLen = end - start + 1
        let status = range != nil ? 206 : 200
        var head = "HTTP/1.1 \(status == 206 ? "206 Partial Content" : "200 OK")\r\n"
        head += "Content-Type: \(mime)\r\nAccess-Control-Allow-Origin: *\r\nAccept-Ranges: bytes\r\nContent-Length: \(contentLen)\r\n"
        if status == 206 {
            head += "Content-Range: bytes \(start)-\(end)/\(total)\r\n"
        }
        head += "Connection: close\r\n\r\n"
        if !sendString(fd, head) { return }
        if method == "HEAD" { return }
        let lower = Int(start)
        let upper = Int(end) + 1
        if lower < 0 || upper > data.count || lower >= upper { return }
        _ = sendAll(fd, data.subdata(in: lower..<upper))
    }

    private func parseSwiftRangeHeader(_ header: String, totalSize: Int64) -> (Int64, Int64)? {
        let h = header.trimmingCharacters(in: .whitespacesAndNewlines)
        guard h.hasPrefix("bytes="), totalSize > 0 else { return nil }
        let spec = String(h.dropFirst(6)).trimmingCharacters(in: .whitespaces)
        if spec.contains(",") { return nil }
        guard let dash = spec.firstIndex(of: "-") else { return nil }
        let startPart = String(spec[..<dash]).trimmingCharacters(in: .whitespaces)
        let endPart = String(spec[spec.index(after: dash)...]).trimmingCharacters(in: .whitespaces)
        var start: Int64
        var end: Int64
        if startPart.isEmpty {
            guard let suffix = Int64(endPart), suffix > 0 else { return nil }
            start = max(0, totalSize - suffix)
            end = totalSize - 1
        } else {
            guard let s = Int64(startPart), s >= 0, s < totalSize else { return nil }
            start = s
            if endPart.isEmpty {
                end = totalSize - 1
            } else {
                guard let e = Int64(endPart), e >= start else { return nil }
                end = min(e, totalSize - 1)
            }
        }
        return (start, end)
    }

    private func readHTTPRequest(_ fd: Int32) -> (method: String, target: String, headers: [String: String])? {
        var data = Data()
        let marker = Data([13, 10, 13, 10])
        var buf = [UInt8](repeating: 0, count: 4096)
        while data.range(of: marker) == nil {
            let n = recv(fd, &buf, buf.count, 0)
            if n <= 0 { return nil }
            data.append(buf, count: n)
            if data.count > 65536 { return nil }
        }
        guard let end = data.range(of: marker) else { return nil }
        let headData = data.subdata(in: 0..<end.lowerBound)
        guard let head = String(data: headData, encoding: .utf8) else { return nil }
        let lines = head.components(separatedBy: "\r\n")
        guard let first = lines.first else { return nil }
        let parts = first.split(separator: " ")
        guard parts.count >= 2 else { return nil }
        var headers: [String: String] = [:]
        for line in lines.dropFirst() {
            if let idx = line.firstIndex(of: ":") {
                let key = line[..<idx].trimmingCharacters(in: .whitespaces).lowercased()
                let value = line[line.index(after: idx)...].trimmingCharacters(in: .whitespaces)
                headers[key] = value
            }
        }
        return (String(parts[0]).uppercased(), String(parts[1]), headers)
    }

    private func startMediaServer(_ args: [String: Any], _ reply: @escaping PluginReply) {
        let forceRestart = (args["forceRestart"] as? Bool) ?? ((args["forceRestart"] as? NSNumber)?.boolValue ?? false)
        mediaServerLock.lock()
        if !forceRestart && mediaServerAlive && mediaServerSocket >= 0 && mediaServerPort > 0 {
            let ep = ["baseUrl": "http://127.0.0.1:\(mediaServerPort)", "token": mediaStreamToken]
            mediaServerLock.unlock()
            reply(.success(ep))
            return
        }
        if mediaServerSocket >= 0 {
            close(mediaServerSocket)
        }
        mediaServerSocket = -1
        mediaServerPort = 0
        mediaServerAlive = false
        let fd = socket(AF_INET, SOCK_STREAM, 0)
        guard fd >= 0 else {
            mediaServerLock.unlock()
            reply(.failure(PluginFailure("MediaServerFailed", "socket() failed")))
            return
        }
        var yes: Int32 = 1
        setsockopt(fd, SOL_SOCKET, SO_REUSEADDR, &yes, socklen_t(MemoryLayout<Int32>.size))
        var addr = sockaddr_in()
        addr.sin_len = UInt8(MemoryLayout<sockaddr_in>.size)
        addr.sin_family = sa_family_t(AF_INET)
        addr.sin_port = 0
        addr.sin_addr = in_addr(s_addr: inet_addr("127.0.0.1"))
        let bindResult = withUnsafePointer(to: &addr) { ptr in
            ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) { sa in
                bind(fd, sa, socklen_t(MemoryLayout<sockaddr_in>.size))
            }
        }
        guard bindResult == 0 else {
            close(fd)
            mediaServerLock.unlock()
            reply(.failure(PluginFailure("MediaServerFailed", "bind() failed")))
            return
        }
        guard listen(fd, 32) == 0 else {
            close(fd)
            mediaServerLock.unlock()
            reply(.failure(PluginFailure("MediaServerFailed", "listen() failed")))
            return
        }
        var bound = sockaddr_in()
        var boundLen = socklen_t(MemoryLayout<sockaddr_in>.size)
        let nameResult = withUnsafeMutablePointer(to: &bound) { ptr in
            ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) { sa in
                getsockname(fd, sa, &boundLen)
            }
        }
        guard nameResult == 0 else {
            close(fd)
            mediaServerLock.unlock()
            reply(.failure(PluginFailure("MediaServerFailed", "getsockname() failed")))
            return
        }
        let port = UInt16(bigEndian: bound.sin_port)
        let token = randomHexToken()
        mediaServerSocket = fd
        mediaServerPort = port
        mediaStreamToken = token
        mediaServerAlive = true
        mediaServerLock.unlock()

        DispatchQueue.global(qos: .utility).async { [weak self] in
            while true {
                var clientAddr = sockaddr_in()
                var clientLen = socklen_t(MemoryLayout<sockaddr_in>.size)
                let cfd = withUnsafeMutablePointer(to: &clientAddr) { ptr in
                    ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) { sa in
                        accept(fd, sa, &clientLen)
                    }
                }
                if cfd < 0 {
                    if errno == EINTR { continue }
                    break
                }
                var noSigPipe: Int32 = 1
                setsockopt(cfd, SOL_SOCKET, SO_NOSIGPIPE, &noSigPipe, socklen_t(MemoryLayout<Int32>.size))
                self?.mediaStreamQueue.async {
                    self?.handleMediaStreamClient(cfd, token: token)
                }
            }
            guard let self = self else { return }
            self.mediaServerLock.lock()
            if self.mediaServerSocket == fd {
                close(fd)
                self.mediaServerSocket = -1
                self.mediaServerPort = 0
                self.mediaStreamToken = ""
                self.mediaServerAlive = false
            }
            self.mediaServerLock.unlock()
        }
        reply(.success(["baseUrl": "http://127.0.0.1:\(port)", "token": token]))
    }

    private func handleMediaStreamClient(_ fd: Int32, token: String) {
        var closeInCompletion = false
        defer {
            if !closeInCompletion {
                close(fd)
            }
        }
        guard let req = readHTTPRequest(fd) else { return }
        let comps = URLComponents(string: "http://127.0.0.1" + req.target)
        let headerToken = req.headers["x-stream-token"] ?? ""
        let queryToken = comps?.queryItems?.first(where: { $0.name == "token" })?.value ?? ""
        if headerToken != token && queryToken != token {
            sendEmptyError(fd, 403, "Forbidden")
            return
        }
        if req.method != "GET" && req.method != "HEAD" {
            sendEmptyError(fd, 405, "Method Not Allowed")
            return
        }
        guard let comps = comps,
              comps.path == "/media",
              let localID = comps.queryItems?.first(where: { $0.name == "localId" })?.value,
              !localID.isEmpty else {
            sendEmptyError(fd, 400, "Bad Request")
            return
        }
        let fetch = PHAsset.fetchAssets(withLocalIdentifiers: [localID], options: nil)
        guard let asset = fetch.firstObject else {
            sendEmptyError(fd, 404, "Not Found")
            return
        }
        let rangeHeader = req.headers["range"] ?? ""
        let isVideo = asset.mediaType == .video

        if !isVideo {
            let imgOpts = PHImageRequestOptions()
            imgOpts.isNetworkAccessAllowed = true
            imgOpts.version = .current
            imgOpts.deliveryMode = .highQualityFormat
            imgOpts.isSynchronous = false
            let sem = DispatchSemaphore(value: 0)
            let resultLock = NSLock()
            var completed = false
            var imageData: Data?
            var imageUTI: String?
            let _ = PHImageManager.default().requestImageDataAndOrientation(
                for: asset,
                options: imgOpts
            ) { data, dataUTI, _, info in
                if let degraded = info?[PHImageResultIsDegradedKey] as? Bool, degraded {
                    return
                }
                resultLock.lock()
                if completed {
                    resultLock.unlock()
                    return
                }
                completed = true
                imageData = data
                imageUTI = dataUTI
                resultLock.unlock()
                sem.signal()
            }
            _ = sem.wait(timeout: .now() + 22)
            resultLock.lock()
            let fetchedData = imageData
            let fetchedUTI = imageUTI
            resultLock.unlock()
            if let fullData = fetchedData, !fullData.isEmpty {
                let resourcesForImage = PHAssetResource.assetResources(for: asset)
                let resFilename = resourcesForImage.first?.originalFilename ?? ""
                let mime = self.mimeTypeForUTI(fetchedUTI, filename: resFilename, mediaType: "image")
                self.sendImageDataResponse(fd, data: fullData, mime: mime, rangeHeader: rangeHeader, method: req.method)
                return
            }
        }

        if isVideo {
            let options = PHVideoRequestOptions()
            options.isNetworkAccessAllowed = true
            options.version = .current
            let sem = DispatchSemaphore(value: 0)
            var localURL: URL?
            PHImageManager.default().requestAVAsset(forVideo: asset, options: options) { avAsset, _, _ in
                if let urlAsset = avAsset as? AVURLAsset {
                    localURL = urlAsset.url
                }
                sem.signal()
            }
            _ = sem.wait(timeout: .now() + 22)
            if let url = localURL, let handle = try? FileHandle(forReadingFrom: url) {
                defer { try? handle.close() }
                let attrs = (try? FileManager.default.attributesOfItem(atPath: url.path)) ?? [:]
                let total = (attrs[.size] as? NSNumber)?.int64Value ?? 0
                let mime = mediaMimeType(filename: url.lastPathComponent, mediaType: "video")
                let range = parseSwiftRangeHeader(rangeHeader, totalSize: total)
                if !rangeHeader.isEmpty && range == nil {
                    sendRangeNotSatisfiable(fd, totalSize: total)
                    return
                }
                let start = range?.0 ?? 0
                let end = range?.1 ?? max(0, total - 1)
                let contentLen = total > 0 ? end - start + 1 : 0
                let status = range != nil ? 206 : 200
                var head = "HTTP/1.1 \(status == 206 ? "206 Partial Content" : "200 OK")\r\n"
                head += "Content-Type: \(mime)\r\nAccess-Control-Allow-Origin: *\r\nAccept-Ranges: bytes\r\nContent-Length: \(contentLen)\r\n"
                if status == 206 {
                    head += "Content-Range: bytes \(start)-\(end)/\(total)\r\n"
                }
                head += "Connection: close\r\n\r\n"
                if !sendString(fd, head) { return }
                if req.method == "HEAD" || contentLen <= 0 { return }
                do {
                    try handle.seek(toOffset: UInt64(start))
                } catch {
                    return
                }
                var remaining = contentLen
                let chunkSize = 64 * 1024
                while remaining > 0 {
                    let want = Int(min(Int64(chunkSize), remaining))
                    guard let d = try? handle.read(upToCount: want), !d.isEmpty else { break }
                    if !sendAll(fd, d) { break }
                    remaining -= Int64(d.count)
                }
                return
            }
        }

        let resources = PHAssetResource.assetResources(for: asset)
        let preferred: [PHAssetResourceType] = isVideo ? [.video, .fullSizeVideo] : [.fullSizePhoto, .photo]
        guard let resource = preferred.compactMap({ type in resources.first(where: { $0.type == type }) }).first ?? resources.first else {
            sendEmptyError(fd, 404, "No Resource")
            return
        }
        let rawName = resource.originalFilename
        let filename = rawName.isEmpty ? (isVideo ? "export.mp4" : "export.jpg") : rawName
        let mime = mediaMimeType(filename: filename, mediaType: isVideo ? "video" : "image")
        let total = resourceFileSize(resource)
        let manager = PHAssetResourceManager.default()
        let options = PHAssetResourceRequestOptions()
        options.isNetworkAccessAllowed = true

        if req.method == "HEAD" {
            if total <= 0 && rangeHeader.isEmpty {
                let head = "HTTP/1.1 200 OK\r\nContent-Type: \(mime)\r\nAccess-Control-Allow-Origin: *\r\nAccept-Ranges: bytes\r\nConnection: close\r\n\r\n"
                _ = sendString(fd, head)
                return
            }
            let range = parseSwiftRangeHeader(rangeHeader, totalSize: total)
            if !rangeHeader.isEmpty && (range == nil || total <= 0) {
                sendRangeNotSatisfiable(fd, totalSize: total)
                return
            }
            let start = range?.0 ?? 0
            let end = range?.1 ?? max(0, total - 1)
            let contentLen = total > 0 ? end - start + 1 : 0
            let status = range != nil ? 206 : 200
            var head = "HTTP/1.1 \(status == 206 ? "206 Partial Content" : "200 OK")\r\n"
            head += "Content-Type: \(mime)\r\nAccess-Control-Allow-Origin: *\r\nAccept-Ranges: bytes\r\nContent-Length: \(contentLen)\r\n"
            if status == 206 {
                head += "Content-Range: bytes \(start)-\(end)/\(total)\r\n"
            }
            head += "Connection: close\r\n\r\n"
            _ = sendString(fd, head)
            return
        }

        if !rangeHeader.isEmpty {
            let range = parseSwiftRangeHeader(rangeHeader, totalSize: total)
            if range == nil || total <= 0 {
                sendRangeNotSatisfiable(fd, totalSize: total)
                return
            }
        }
        let hasTotal = total > 0
        let parsedRange = hasTotal ? parseSwiftRangeHeader(rangeHeader, totalSize: total) : nil
        let start = parsedRange?.0 ?? 0
        let end = parsedRange?.1 ?? (hasTotal ? total - 1 : 0)
        let contentLen = hasTotal ? (end - start + 1) : 0
        let useRange = parsedRange != nil

        func fallbackHead() -> String {
            if !hasTotal {
                return "HTTP/1.1 200 OK\r\nContent-Type: \(mime)\r\nAccess-Control-Allow-Origin: *\r\nAccept-Ranges: bytes\r\nConnection: close\r\n\r\n"
            }
            let status = useRange ? 206 : 200
            var head = "HTTP/1.1 \(status == 206 ? "206 Partial Content" : "200 OK")\r\n"
            head += "Content-Type: \(mime)\r\nAccess-Control-Allow-Origin: *\r\nAccept-Ranges: bytes\r\nContent-Length: \(contentLen)\r\n"
            if status == 206 {
                head += "Content-Range: bytes \(start)-\(end)/\(total)\r\n"
            }
            head += "Connection: close\r\n\r\n"
            return head
        }

        closeInCompletion = true
        var headersSent = false
        var offset: Int64 = 0
        var sent: Int64 = 0
        var requestID: PHAssetResourceDataRequestID?
        var cancelNeeded = false
        let rid = manager.requestData(
            for: resource,
            options: options,
            dataReceivedHandler: { data in
                if data.isEmpty { return }
                if !headersSent {
                    headersSent = true
                    if !self.sendString(fd, fallbackHead()) {
                        if let id = requestID {
                            manager.cancelDataRequest(id)
                        } else {
                            cancelNeeded = true
                        }
                        return
                    }
                }
                if !hasTotal {
                    if !self.sendAll(fd, data) {
                        if let id = requestID {
                            manager.cancelDataRequest(id)
                        } else {
                            cancelNeeded = true
                        }
                    }
                    return
                }
                if sent >= contentLen {
                    if let id = requestID {
                        manager.cancelDataRequest(id)
                    } else {
                        cancelNeeded = true
                    }
                    return
                }
                let chunkStart = offset
                let chunkEnd = offset + Int64(data.count) - 1
                offset += Int64(data.count)
                if chunkEnd < start || chunkStart > end { return }
                let sliceStart = Int(max(start, chunkStart) - chunkStart)
                let sliceEnd = Int(min(end, chunkEnd) - chunkStart + 1)
                if sliceStart < sliceEnd && sliceEnd <= data.count {
                    let sub = data.subdata(in: sliceStart..<sliceEnd)
                    if self.sendAll(fd, sub) {
                        sent += Int64(sub.count)
                        if sent >= contentLen {
                            if let id = requestID {
                                manager.cancelDataRequest(id)
                            } else {
                                cancelNeeded = true
                            }
                        }
                    } else {
                        if let id = requestID {
                            manager.cancelDataRequest(id)
                        } else {
                            cancelNeeded = true
                        }
                    }
                }
            },
            completionHandler: { _ in
                if !headersSent {
                    self.sendEmptyError(fd, 502, "Bad Gateway")
                }
                close(fd)
            }
        )
        requestID = rid
        if cancelNeeded {
            manager.cancelDataRequest(rid)
        }
    }

    // MARK: - Move to system Trash (Recently Deleted, recoverable for 30 days)

    private func trashAssets(_ args: [String: Any], _ reply: @escaping PluginReply) {
        let localIDs = args["localIds"] as? [String] ?? []
        if localIDs.isEmpty {
            reply(.success(["outcomes": []]))
            return
        }
        let fetch = PHAsset.fetchAssets(withLocalIdentifiers: localIDs, options: nil)
        var found = Set<String>()
        fetch.enumerateObjects { asset, _, _ in
            found.insert(asset.localIdentifier)
        }
        if fetch.count == 0 {
            let outcomes = localIDs.map { id -> [String: Any] in
                ["localId": id, "status": "failed", "error": "asset not found"]
            }
            reply(.success(["outcomes": outcomes]))
            return
        }
        PHPhotoLibrary.shared().performChanges({
            PHAssetChangeRequest.deleteAssets(fetch)
        }, completionHandler: { success, error in
            if success {
                let outcomes = localIDs.map { id -> [String: Any] in
                    if found.contains(id) {
                        return ["localId": id, "status": "confirmed_deleted"]
                    }
                    return ["localId": id, "status": "failed", "error": "asset not found"]
                }
                reply(.success(["outcomes": outcomes]))
                return
            }
            let nsError = error as NSError?
            // PHPhotosError.userCancelled has code 3072.
            let cancelled = nsError?.code == 3072
            let message = nsError?.localizedDescription ?? "system trash failed"
            let outcomes = localIDs.map { id -> [String: Any] in
                guard found.contains(id) else {
                    return ["localId": id, "status": "failed", "error": "asset not found"]
                }
                if cancelled {
                    return ["localId": id, "status": "cancelled"]
                }
                return ["localId": id, "status": "failed", "error": message]
            }
            reply(.success(["outcomes": outcomes]))
        })
    }
}

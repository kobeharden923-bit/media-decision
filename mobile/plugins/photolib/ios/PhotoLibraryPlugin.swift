import Foundation
import UIKit
import Photos
import AVFoundation
import CoreGraphics
import Darwin

final class PhotoLibraryPlugin: MyGoPlugin {
    private let mediaServerLock = NSLock()
    private var mediaServerSocket: Int32 = -1
    private var mediaServerPort: UInt16 = 0
    private var mediaStreamToken: String = ""
    private var mediaServerAlive: Bool = false
    private let mediaStreamQueue = DispatchQueue(label: "dev.mygo.photolib.media-stream", attributes: .concurrent)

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
        default:
            reply(.failure(PluginFailure("NoMethod", method)))
        }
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

import Foundation
import UIKit
import Photos
import AVFoundation
import CoreGraphics

final class PhotoLibraryPlugin: MyGoPlugin {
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
        case "listAlbums":
            listAlbums(reply)
        case "scanAssets":
            scanAssets(args, reply)
        case "getFrames":
            getFrames(args, reply)
        case "exportMedia":
            exportMedia(args, reply)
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

    // MARK: - Export original media (stream to temp file, never base64)

    private func exportMimeType(filename: String, mediaType: String) -> String {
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
        default: return mediaType == "video" ? "video/mp4" : "image/jpeg"
        }
    }

    private func exportExtension(filename: String, isVideo: Bool) -> String {
        let ext = (filename as NSString).pathExtension.lowercased()
        let allowed = ["mp4", "mov", "m4v", "webm", "mkv", "avi", "3gp", "jpg", "jpeg", "png", "webp", "heic"]
        if allowed.contains(ext) { return ext }
        return isVideo ? "mp4" : "jpg"
    }

    private func exportMedia(_ args: [String: Any], _ reply: @escaping PluginReply) {
        let localID = args["localId"] as? String ?? ""
        let requestedType = args["mediaType"] as? String ?? ""
        let maxBytes = int64Value(args, "maxBytes", Int64(256) * 1024 * 1024)
        DispatchQueue.global(qos: .userInitiated).async {
            let fetch = PHAsset.fetchAssets(withLocalIdentifiers: [localID], options: nil)
            guard let asset = fetch.firstObject else {
                reply(.failure(PluginFailure("ExportFailed", "asset not found: \(localID)")))
                return
            }
            let isVideo = asset.mediaType == .video || requestedType == "video"
            let resources = PHAssetResource.assetResources(for: asset)
            let preferred: [PHAssetResourceType] = isVideo ? [.video, .fullSizeVideo] : [.photo, .fullSizePhoto]
            guard let resource = preferred.compactMap({ type in resources.first(where: { $0.type == type }) }).first ?? resources.first else {
                reply(.failure(PluginFailure("ExportFailed", "no asset resource available")))
                return
            }
            let rawFilename = resource.originalFilename
            let filename = rawFilename.isEmpty ? (isVideo ? "export.mp4" : "export.jpg") : rawFilename
            let mediaType = requestedType.isEmpty ? (isVideo ? "video" : "image") : requestedType
            let mimeType = self.exportMimeType(filename: filename, mediaType: mediaType)
            let ext = self.exportExtension(filename: filename, isVideo: isVideo)
            let fileURL = FileManager.default.temporaryDirectory
                .appendingPathComponent("md-export-\(UUID().uuidString).\(ext)")
            guard FileManager.default.createFile(atPath: fileURL.path, contents: nil, attributes: nil) else {
                reply(.failure(PluginFailure("ExportFailed", "cannot create temporary export file")))
                return
            }
            let handle: FileHandle
            do {
                handle = try FileHandle(forWritingTo: fileURL)
            } catch {
                try? FileManager.default.removeItem(at: fileURL)
                reply(.failure(PluginFailure("ExportFailed", "cannot open temporary export file: \(error.localizedDescription)")))
                return
            }

            let lock = NSLock()
            var replied = false
            var handleClosed = false
            var totalBytes: Int64 = 0
            var requestID: PHAssetResourceDataRequestID?
            var cancelPending = false
            let manager = PHAssetResourceManager.default()

            let closeHandleLocked: () -> Void = {
                if !handleClosed {
                    handleClosed = true
                    try? handle.close()
                }
            }
            let cleanup: () -> Void = {
                lock.lock()
                closeHandleLocked()
                lock.unlock()
                try? FileManager.default.removeItem(at: fileURL)
            }
            let failOnce: (String) -> Void = { message in
                lock.lock()
                if replied {
                    lock.unlock()
                    return
                }
                replied = true
                if requestID == nil {
                    cancelPending = true
                }
                let rid = requestID
                lock.unlock()
                if let rid = rid {
                    manager.cancelDataRequest(rid)
                }
                cleanup()
                reply(.failure(PluginFailure("ExportFailed", message)))
            }

            let options = PHAssetResourceRequestOptions()
            options.isNetworkAccessAllowed = false
            let rid = manager.requestData(
                for: resource,
                options: options,
                dataReceivedHandler: { data in
                    lock.lock()
                    if replied || handleClosed {
                        lock.unlock()
                        return
                    }
                    totalBytes += Int64(data.count)
                    if maxBytes > 0 && totalBytes > maxBytes {
                        cancelPending = true
                        lock.unlock()
                        failOnce("原文件超过大小上限 \(maxBytes) 字节")
                        return
                    }
                    do {
                        try handle.write(contentsOf: data)
                        lock.unlock()
                    } catch {
                        lock.unlock()
                        failOnce("写入临时文件失败: \(error.localizedDescription)")
                    }
                },
                completionHandler: { error in
                    lock.lock()
                    if replied {
                        lock.unlock()
                        return
                    }
                    replied = true
                    let savedTotal = totalBytes
                    closeHandleLocked()
                    lock.unlock()
                    if let error = error {
                        try? FileManager.default.removeItem(at: fileURL)
                        reply(.failure(PluginFailure("ExportFailed", error.localizedDescription)))
                        return
                    }
                    reply(.success([
                        "path": fileURL.path,
                        "mimeType": mimeType,
                        "size": savedTotal,
                        "filename": filename,
                    ]))
                }
            )
            lock.lock()
            requestID = rid
            let shouldCancel = cancelPending
            lock.unlock()
            if shouldCancel {
                manager.cancelDataRequest(rid)
            }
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

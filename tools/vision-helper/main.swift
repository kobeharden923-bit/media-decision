import Foundation
import Vision
import CoreGraphics
import ImageIO
import CoreImage

struct HelperResponse: Encodable {
    var id: String
    var ok: Bool
    var version: String?
    var platform: String?
    var error: String?
    var person_count: Int?
    var face_count: Int?
    var max_face_area: Double?
    var sharpness: Double?
    var brightness: Double?
    var ocr_text: String?
    var feature_dim: Int?
    var feature_vec_b64: String?
    var latency_ms: Int?
}

struct AnalyzePayload {
    var personCount = 0
    var faceCount = 0
    var maxFaceArea = 0.0
    var sharpness = 0.0
    var brightness = 0.0
    var ocrLines: [String] = []
    var ocrSeen = Set<String>()
    var featureDim = 0
    var featureVecB64 = ""
}

func writeLine(_ obj: HelperResponse) {
    let encoder = JSONEncoder()
    encoder.outputFormatting = [.withoutEscapingSlashes]
    guard let data = try? encoder.encode(obj) else { return }
    var line = data
    line.append(0x0A)
    FileHandle.standardOutput.write(line)
}

func fail(_ id: String, _ message: String) -> HelperResponse {
    HelperResponse(id: id, ok: false, error: message)
}

func orientationFor(url: URL) -> CGImagePropertyOrientation {
    guard let source = CGImageSourceCreateWithURL(url as CFURL, nil),
          let props = CGImageSourceCopyPropertiesAtIndex(source, 0, nil) as? [CFString: Any],
          let raw = props[kCGImagePropertyOrientation] as? UInt32,
          let o = CGImagePropertyOrientation(rawValue: raw) else {
        return .up
    }
    return o
}

func imageStats(_ cg: CGImage) -> (Double, Double) {
    let srcW = cg.width
    let srcH = cg.height
    if srcW <= 0 || srcH <= 0 { return (0, 0) }
    let scale = min(1.0, 128.0 / Double(max(srcW, srcH)))
    let w = max(1, Int((Double(srcW) * scale).rounded()))
    let h = max(1, Int((Double(srcH) * scale).rounded()))
    var gray = [UInt8](repeating: 0, count: w * h)
    let colorSpace = CGColorSpaceCreateDeviceGray()
    let ok: Bool = gray.withUnsafeMutableBytes { buf in
        guard let ctx = CGContext(
            data: buf.baseAddress,
            width: w,
            height: h,
            bitsPerComponent: 8,
            bytesPerRow: w,
            space: colorSpace,
            bitmapInfo: CGImageAlphaInfo.none.rawValue
        ) else { return false }
        ctx.interpolationQuality = .high
        ctx.draw(cg, in: CGRect(x: 0, y: 0, width: w, height: h))
        return true
    }
    if !ok { return (0, 0) }
    let total = w * h
    var sum = 0.0
    for v in gray { sum += Double(v) }
    let mean = sum / Double(total)
    let brightness = max(0.0, min(100.0, mean * 100.0 / 255.0))
    if w < 3 || h < 3 {
        return (0.0, (brightness * 100).rounded() / 100)
    }
    var lapSum = 0.0
    var lapSq = 0.0
    var count = 0.0
    for y in 1..<(h - 1) {
        for x in 1..<(w - 1) {
            let c = Double(gray[y * w + x])
            let l = Double(gray[y * w + x - 1])
            let r = Double(gray[y * w + x + 1])
            let u = Double(gray[(y - 1) * w + x])
            let d = Double(gray[(y + 1) * w + x])
            let lap = 4.0 * c - l - r - u - d
            lapSum += lap
            lapSq += lap * lap
            count += 1.0
        }
    }
    if count <= 0 { return (0.0, (brightness * 100).rounded() / 100) }
    let lapMean = lapSum / count
    let variance = max(0.0, lapSq / count - lapMean * lapMean)
    let rms = sqrt(variance)
    let sharpness = max(0.0, min(100.0, rms / 2.55))
    return ((sharpness * 100).rounded() / 100, (brightness * 100).rounded() / 100)
}

func featureVector(_ obs: VNFeaturePrintObservation) -> (Int, String) {
    guard obs.elementType == .float, obs.elementCount > 0 else { return (0, "") }
    let dim = obs.elementCount
    let data = obs.data
    let expected = dim * MemoryLayout<Float32>.size
    if data.count < expected { return (0, "") }
    var values = [Float32](repeating: 0, count: dim)
    data.withUnsafeBytes { raw in
        let base = raw.bindMemory(to: UInt8.self).baseAddress!
        for i in 0..<dim {
            let off = i * 4
            let bits = UInt32(base[off])
                | (UInt32(base[off + 1]) << 8)
                | (UInt32(base[off + 2]) << 16)
                | (UInt32(base[off + 3]) << 24)
            values[i] = Float32(bitPattern: bits)
        }
    }
    var norm = 0.0
    for v in values { norm += Double(v) * Double(v) }
    norm = sqrt(norm)
    if norm > 0 {
        for i in 0..<dim { values[i] = Float32(Double(values[i]) / norm) }
    }
    var out = Data(capacity: expected)
    for v in values {
        var bits = v.bitPattern.littleEndian
        withUnsafeBytes(of: &bits) { out.append(contentsOf: $0) }
    }
    return (dim, out.base64EncodedString())
}

func analyzeRequest(id: String, paths: [String]) -> HelperResponse {
    let start = Date()
    if paths.isEmpty { return fail(id, "paths is empty") }
    let usable = Array(paths.prefix(4))
    var payload = AnalyzePayload()
    var validFrames = 0
    var firstFrame = true
    for path in usable {
        let url = URL(fileURLWithPath: path)
        guard FileManager.default.fileExists(atPath: path),
              let source = CGImageSourceCreateWithURL(url as CFURL, nil),
              let cgImage = CGImageSourceCreateImageAtIndex(source, 0, nil) else {
            return fail(id, "invalid or missing image: \(path)")
        }
        let orientation = orientationFor(url: url)
        let handler = VNImageRequestHandler(cgImage: cgImage, orientation: orientation, options: [:])
        do {
            let human = VNDetectHumanRectanglesRequest()
            let face = VNDetectFaceRectanglesRequest()
            let text = VNRecognizeTextRequest()
            text.recognitionLevel = .fast
            text.recognitionLanguages = ["zh-Hans", "en-US"]
            text.usesLanguageCorrection = false
            try handler.perform([human, face, text])
            payload.personCount = max(payload.personCount, human.results?.count ?? 0)
            let faces = face.results ?? []
            payload.faceCount = max(payload.faceCount, faces.count)
            for f in faces {
                let area = Double(f.boundingBox.width) * Double(f.boundingBox.height)
                if area > payload.maxFaceArea { payload.maxFaceArea = area }
            }
            for observation in (text.results ?? []) {
                if let line = observation.topCandidates(1).first?.string.trimmingCharacters(in: .whitespacesAndNewlines),
                   !line.isEmpty, !payload.ocrSeen.contains(line) {
                    payload.ocrSeen.insert(line)
                    payload.ocrLines.append(line)
                }
            }
            if firstFrame {
                let featureReq = VNGenerateImageFeaturePrintRequest()
                if (try? handler.perform([featureReq])) != nil,
                   let obs = featureReq.results?.first as? VNFeaturePrintObservation {
                    let fv = featureVector(obs)
                    payload.featureDim = fv.0
                    payload.featureVecB64 = fv.1
                }
            }
            let stats = imageStats(cgImage)
            payload.sharpness += stats.0
            payload.brightness += stats.1
            validFrames += 1
            firstFrame = false
        } catch {
            return fail(id, "vision request failed for \(path): \(error.localizedDescription)")
        }
    }
    if validFrames == 0 { return fail(id, "no valid frames") }
    var ocrText = payload.ocrLines.joined(separator: "\n")
    if ocrText.count > 2000 {
        ocrText = String(ocrText.prefix(2000))
    }
    let latency = max(0, Int(Date().timeIntervalSince(start) * 1000.0))
    return HelperResponse(
        id: id,
        ok: true,
        person_count: payload.personCount,
        face_count: payload.faceCount,
        max_face_area: (payload.maxFaceArea * 10000.0).rounded() / 10000.0,
        sharpness: ((payload.sharpness / Double(validFrames)) * 100.0).rounded() / 100.0,
        brightness: ((payload.brightness / Double(validFrames)) * 100.0).rounded() / 100.0,
        ocr_text: ocrText,
        feature_dim: payload.featureDim,
        feature_vec_b64: payload.featureVecB64,
        latency_ms: latency
    )
}

func handleLine(_ line: String) -> HelperResponse? {
    let trimmed = line.trimmingCharacters(in: .whitespacesAndNewlines)
    if trimmed.isEmpty { return nil }
    guard let data = trimmed.data(using: .utf8),
          let obj = try? JSONSerialization.jsonObject(with: data, options: []),
          let dict = obj as? [String: Any] else {
        return fail("", "invalid JSON command")
    }
    let id = dict["id"] as? String ?? ""
    let op = dict["op"] as? String ?? ""
    switch op {
    case "ping":
        return HelperResponse(id: id, ok: true, version: "1", platform: "darwin-vision")
    case "analyze":
        let paths = (dict["paths"] as? [String]) ?? []
        return autoreleasepool { analyzeRequest(id: id, paths: paths) }
    default:
        return fail(id, "unknown op: \(op)")
    }
}

while let line = readLine(strippingNewline: true) {
    autoreleasepool {
        if let response = handleLine(line) {
            writeLine(response)
        } else if !line.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
            writeLine(fail("", "invalid command"))
        }
    }
}

package dev.mygo

import android.Manifest
import android.annotation.TargetApi
import android.app.Activity
import android.app.Fragment
import android.content.ContentUris
import android.content.Context
import android.content.Intent
import android.content.IntentSender
import android.content.pm.PackageManager
import android.database.Cursor
import android.graphics.Bitmap
import android.graphics.BitmapFactory
import android.media.MediaMetadataRetriever
import android.net.Uri
import android.os.Build
import android.provider.MediaStore
import android.util.Base64
import android.util.Size
import org.json.JSONArray
import org.json.JSONObject
import java.io.ByteArrayOutputStream
import java.io.File
import java.io.FileOutputStream
import java.util.concurrent.atomic.AtomicInteger

/**
 * Native photo library access via MediaStore + MediaMetadataRetriever.
 * Runs on MyGo's plugin UI thread unless work is moved to a worker thread.
 */
class PhotoLibraryPlugin : MyGoPlugin {
    companion object {
        private const val COL_ID = "_id"
        private const val COL_NAME = "_display_name"
        private const val COL_SIZE = "_size"
        private const val COL_DATE_TAKEN = "datetaken"
        private const val COL_DATE_ADDED = "date_added"
        private const val COL_WIDTH = "width"
        private const val COL_HEIGHT = "height"
        private const val COL_BUCKET = "bucket_display_name"
        private const val COL_DURATION = "duration"
        private const val MAX_TRASH_BATCH = 200
        private val nextRequestCode = AtomicInteger(1)
    }

    private data class AssetMeta(
        val localId: String,
        val filename: String,
        val albumName: String,
        val mediaType: String,
        val size: Long,
        val takenAt: Long,
        val width: Int,
        val height: Int,
        val duration: Double,
    ) {
        fun toJson(): JSONObject = JSONObject()
            .put("localId", localId)
            .put("filename", filename)
            .put("albumName", albumName)
            .put("mediaType", mediaType)
            .put("size", size)
            .put("takenAt", takenAt)
            .put("width", width)
            .put("height", height)
            .put("duration", duration)
    }

    private data class AlbumBucket(
        val name: String,
        var count: Int,
        var coverLocalId: String,
        var coverMediaType: String,
        var latestTakenAt: Long,
    ) {
        fun toJson(): JSONObject = JSONObject()
            .put("name", name)
            .put("count", count)
            .put("coverLocalId", coverLocalId)
            .put("coverMediaType", coverMediaType)
            .put("latestTakenAt", latestTakenAt)
    }

    override fun call(method: String, args: JSONObject, reply: PluginReply) {
        when (method) {
            "requestPermission" -> requestPermission(reply)
            "listAlbums" -> listAlbums(reply)
            "scanAssets" -> scanAssets(args, reply)
            "getFrames" -> getFrames(args, reply)
            "exportMedia" -> exportMedia(args, reply)
            "trashAssets" -> trashAssets(args, reply)
            else -> reply.failure(PluginFailure("NoMethod", method))
        }
    }

    // MARK: - Permission

    private fun granted(perm: String): Boolean =
        PluginHost.context.checkSelfPermission(perm) == PackageManager.PERMISSION_GRANTED

    private fun requiredPermissions(): Array<String> = when {
        Build.VERSION.SDK_INT >= 34 -> arrayOf(
            Manifest.permission.READ_MEDIA_IMAGES,
            Manifest.permission.READ_MEDIA_VIDEO,
            Manifest.permission.READ_MEDIA_VISUAL_USER_SELECTED,
        )
        Build.VERSION.SDK_INT >= 33 -> arrayOf(
            Manifest.permission.READ_MEDIA_IMAGES,
            Manifest.permission.READ_MEDIA_VIDEO,
        )
        else -> arrayOf(Manifest.permission.READ_EXTERNAL_STORAGE)
    }

    private fun permissionStatus(): String {
        if (Build.VERSION.SDK_INT >= 33) {
            val images = granted(Manifest.permission.READ_MEDIA_IMAGES)
            val videos = granted(Manifest.permission.READ_MEDIA_VIDEO)
            if (images && videos) return "authorized"
            if (Build.VERSION.SDK_INT >= 34 && granted(Manifest.permission.READ_MEDIA_VISUAL_USER_SELECTED)) {
                return "limited"
            }
            return "denied"
        }
        return if (granted(Manifest.permission.READ_EXTERNAL_STORAGE)) "authorized" else "denied"
    }

    private fun requestPermission(reply: PluginReply) {
        val current = permissionStatus()
        if (current == "authorized" || current == "limited") {
            reply.success(JSONObject().put("status", current))
            return
        }
        PluginHost.requestPermissions(requiredPermissions()) { _ ->
            reply.success(JSONObject().put("status", permissionStatus()))
        }
    }

    // MARK: - Albums & metadata

    private fun listAlbums(reply: PluginReply) {
        Thread {
            try {
                val ctx = PluginHost.context
                val buckets = HashMap<String, AlbumBucket>()
                queryAlbums(ctx, true, buckets)
                queryAlbums(ctx, false, buckets)
                val sorted = buckets.values.sortedWith(
                    compareByDescending<AlbumBucket> { it.count }
                        .thenByDescending { it.latestTakenAt }
                        .thenBy { it.name },
                )
                val arr = JSONArray()
                for (b in sorted) arr.put(b.toJson())
                reply.success(JSONObject().put("albums", arr))
            } catch (e: Exception) {
                reply.failure(PluginFailure("ListAlbumsFailed", e.message ?: e.toString()))
            }
        }.start()
    }

    private fun queryAlbums(ctx: Context, images: Boolean, buckets: MutableMap<String, AlbumBucket>) {
        val projection = arrayOf(COL_ID, COL_BUCKET, COL_DATE_TAKEN, COL_DATE_ADDED)
        val sort = "$COL_DATE_TAKEN DESC, $COL_DATE_ADDED DESC"
        val uri = if (images) MediaStore.Images.Media.EXTERNAL_CONTENT_URI else MediaStore.Video.Media.EXTERNAL_CONTENT_URI
        val prefix = if (images) "image:" else "video:"
        val mediaType = if (images) "image" else "video"
        ctx.contentResolver.query(uri, projection, null, null, sort)?.use { c ->
            while (c.moveToNext()) {
                val id = c.longOf(COL_ID, -1L)
                if (id < 0) continue
                val name = c.stringOf(COL_BUCKET)
                val dateTaken = c.longOf(COL_DATE_TAKEN, 0L)
                val dateAdded = c.longOf(COL_DATE_ADDED, 0L)
                val takenAt = if (dateTaken > 0) dateTaken / 1000L else dateAdded
                val localId = prefix + id
                val existing = buckets[name]
                if (existing == null) {
                    buckets[name] = AlbumBucket(
                        name = name,
                        count = 1,
                        coverLocalId = localId,
                        coverMediaType = mediaType,
                        latestTakenAt = takenAt,
                    )
                } else {
                    existing.count++
                    if (takenAt > existing.latestTakenAt) {
                        existing.latestTakenAt = takenAt
                        existing.coverLocalId = localId
                        existing.coverMediaType = mediaType
                    }
                }
            }
        }
    }

    private fun scanAssets(args: JSONObject, reply: PluginReply) {
        val since = args.optLong("sinceTimestamp", 0L)
        val offset = maxOf(0, args.optInt("offset", 0))
        val requestedLimit = args.optInt("limit", 0)
        val albumsArr = args.optJSONArray("albums")
        val albums: List<String>? = if (albumsArr != null && albumsArr.length() > 0) {
            val list = ArrayList<String>(albumsArr.length())
            for (i in 0 until albumsArr.length()) {
                list.add(albumsArr.optString(i, ""))
            }
            list
        } else {
            null
        }
        Thread {
            try {
                val ctx = PluginHost.context
                // Fetching the top (offset + limit + 1) from each media type
                // is sufficient to produce a globally sorted page.
                val perFetch = if (requestedLimit > 0) offset.toLong() + requestedLimit.toLong() + 1L else Long.MAX_VALUE
                val merged = ArrayList<AssetMeta>()
                queryMedia(ctx, true, since, albums, perFetch, merged)
                queryMedia(ctx, false, since, albums, perFetch, merged)
                merged.sortWith(compareByDescending<AssetMeta> { it.takenAt }.thenBy { it.localId })

                val start = minOf(offset, merged.size)
                val end = if (requestedLimit > 0) minOf(merged.size, start + requestedLimit) else merged.size
                val items = JSONArray()
                for (i in start until end) items.put(merged[i].toJson())
                val hasMore = requestedLimit > 0 && merged.size > offset + requestedLimit
                reply.success(JSONObject().put("items", items).put("hasMore", hasMore))
            } catch (e: Exception) {
                reply.failure(PluginFailure("ScanFailed", e.message ?: e.toString()))
            }
        }.start()
    }

    private fun queryMedia(ctx: Context, images: Boolean, since: Long, albums: List<String>?, limit: Long, out: MutableList<AssetMeta>) {
        // Images have no duration column on API 26-28 / some OEM ROMs;
        // only include it when querying the video table.
        val projection = if (images) {
            arrayOf(
                COL_ID, COL_NAME, COL_SIZE, COL_DATE_TAKEN, COL_DATE_ADDED,
                COL_WIDTH, COL_HEIGHT, COL_BUCKET,
            )
        } else {
            arrayOf(
                COL_ID, COL_NAME, COL_SIZE, COL_DATE_TAKEN, COL_DATE_ADDED,
                COL_WIDTH, COL_HEIGHT, COL_BUCKET, COL_DURATION,
            )
        }
        val clauses = ArrayList<String>()
        val selArgs = ArrayList<String>()
        if (since > 0) {
            val ms = since * 1000L
            clauses.add("($COL_DATE_TAKEN >= ? OR (($COL_DATE_TAKEN IS NULL OR $COL_DATE_TAKEN = 0) AND $COL_DATE_ADDED >= ?))")
            selArgs.add(ms.toString())
            selArgs.add(since.toString())
        }
        if (albums != null && albums.isNotEmpty()) {
            val includeEmpty = albums.any { it.isEmpty() }
            val nonEmpty = albums.filter { it.isNotEmpty() }.distinct()
            val albumParts = ArrayList<String>()
            if (nonEmpty.isNotEmpty()) {
                val placeholders = nonEmpty.joinToString(",") { "?" }
                albumParts.add("$COL_BUCKET IN ($placeholders)")
                selArgs.addAll(nonEmpty)
            }
            if (includeEmpty) {
                albumParts.add("($COL_BUCKET IS NULL OR $COL_BUCKET = '')")
            }
            if (albumParts.isNotEmpty()) {
                clauses.add("(" + albumParts.joinToString(" OR ") + ")")
            }
        }
        val selection = if (clauses.isEmpty()) null else clauses.joinToString(" AND ")
        val selectionArgs = if (selArgs.isEmpty()) null else selArgs.toTypedArray()
        val sort = "$COL_DATE_TAKEN DESC, $COL_DATE_ADDED DESC"
        val uri = if (images) MediaStore.Images.Media.EXTERNAL_CONTENT_URI else MediaStore.Video.Media.EXTERNAL_CONTENT_URI
        val resolver = ctx.contentResolver
        val prefix = if (images) "image:" else "video:"
        val mediaType = if (images) "image" else "video"
        resolver.query(uri, projection, selection, selectionArgs, sort)?.use { c ->
            var count = 0L
            while (count < limit && c.moveToNext()) {
                val id = c.longOf(COL_ID, -1L)
                if (id < 0) continue
                val dateTaken = c.longOf(COL_DATE_TAKEN, 0L)
                val dateAdded = c.longOf(COL_DATE_ADDED, 0L)
                val takenAt = if (dateTaken > 0) dateTaken / 1000L else dateAdded
                val duration = if (images) 0.0 else c.longOf(COL_DURATION, 0L) / 1000.0
                out.add(AssetMeta(
                    localId = prefix + id,
                    filename = c.stringOf(COL_NAME),
                    albumName = c.stringOf(COL_BUCKET),
                    mediaType = mediaType,
                    size = c.longOf(COL_SIZE, 0L),
                    takenAt = takenAt,
                    width = c.longOf(COL_WIDTH, 0L).toInt(),
                    height = c.longOf(COL_HEIGHT, 0L).toInt(),
                    duration = duration,
                ))
                count++
            }
        }
    }

    private fun Cursor.longOf(name: String, fallback: Long): Long {
        val i = getColumnIndex(name)
        return if (i >= 0 && !isNull(i)) getLong(i) else fallback
    }

    private fun Cursor.stringOf(name: String): String {
        val i = getColumnIndex(name)
        return if (i >= 0 && !isNull(i)) getString(i) ?: "" else ""
    }

    // MARK: - Preview frames

    private fun getFrames(args: JSONObject, reply: PluginReply) {
        val localId = args.optString("localId")
        val mediaType = args.optString("mediaType")
        val maxWidth = maxOf(64, args.optInt("maxWidth", 512))
        val count = args.optInt("count", 4).coerceIn(1, 6)
        Thread {
            try {
                val ctx = PluginHost.context
                val parsed = parseLocalId(localId) ?: throw IllegalArgumentException("invalid localId: $localId")
                val uri = contentUri(parsed.first, parsed.second)
                val isVideo = !parsed.first || mediaType == "video"
                val frames: List<String>
                val duration: Double
                if (!isVideo) {
                    frames = listOf(imageFrame(ctx, uri, maxWidth))
                    duration = 0.0
                } else {
                    val res = videoFrames(ctx, uri, maxWidth, count)
                    frames = res.first
                    duration = res.second
                }
                val arr = JSONArray()
                for (f in frames) arr.put(f)
                reply.success(JSONObject().put("frames", arr).put("duration", duration))
            } catch (e: Exception) {
                reply.failure(PluginFailure("FrameFailed", e.message ?: e.toString()))
            }
        }.start()
    }

    private fun parseLocalId(localId: String): Pair<Boolean, Long>? {
        val idx = localId.indexOf(':')
        if (idx <= 0) return null
        val kind = localId.substring(0, idx)
        val id = localId.substring(idx + 1).toLongOrNull() ?: return null
        return when (kind) {
            "image" -> true to id
            "video" -> false to id
            else -> null
        }
    }

    private fun contentUri(images: Boolean, id: Long): Uri {
        val base = if (images) MediaStore.Images.Media.EXTERNAL_CONTENT_URI else MediaStore.Video.Media.EXTERNAL_CONTENT_URI
        return ContentUris.withAppendedId(base, id)
    }

    private fun imageFrame(ctx: Context, uri: Uri, maxWidth: Int): String {
        var bitmap: Bitmap? = null
        try {
            bitmap = if (Build.VERSION.SDK_INT >= 29) {
                loadThumbnailApi29(ctx, uri, maxWidth)
            } else {
                decodeSampledBitmap(ctx, uri, maxWidth)
            }
            return compressJpeg(bitmap)
        } finally {
            bitmap?.recycle()
        }
    }

    @TargetApi(29)
    private fun loadThumbnailApi29(ctx: Context, uri: Uri, maxWidth: Int): Bitmap {
        return ctx.contentResolver.loadThumbnail(uri, Size(maxWidth, maxWidth), null)
            ?: throw IllegalStateException("thumbnail unavailable")
    }

    private fun decodeSampledBitmap(ctx: Context, uri: Uri, maxWidth: Int): Bitmap {
        val resolver = ctx.contentResolver
        val bounds = BitmapFactory.Options().apply { inJustDecodeBounds = true }
        resolver.openInputStream(uri)?.use { BitmapFactory.decodeStream(it, null, bounds) }
        if (bounds.outWidth <= 0 || bounds.outHeight <= 0) throw IllegalStateException("invalid image")
        var sample = 1
        while (bounds.outWidth / sample > maxWidth * 2 || bounds.outHeight / sample > maxWidth * 2) {
            sample *= 2
        }
        val opts = BitmapFactory.Options().apply { inSampleSize = sample }
        val decoded = resolver.openInputStream(uri)?.use { BitmapFactory.decodeStream(it, null, opts) }
            ?: throw IllegalStateException("image decode failed")
        val longest = maxOf(decoded.width, decoded.height)
        if (longest > maxWidth && longest > 0) {
            val scale = maxWidth.toDouble() / longest
            val w = maxOf(1, (decoded.width * scale).toInt())
            val h = maxOf(1, (decoded.height * scale).toInt())
            val scaled = Bitmap.createScaledBitmap(decoded, w, h, true)
            if (scaled !== decoded) decoded.recycle()
            return scaled
        }
        return decoded
    }

    private fun videoFrames(ctx: Context, uri: Uri, maxWidth: Int, count: Int): Pair<List<String>, Double> {
        val retriever = MediaMetadataRetriever()
        try {
            retriever.setDataSource(ctx, uri)
            val durationMs = retriever.extractMetadata(MediaMetadataRetriever.METADATA_KEY_DURATION)?.toLongOrNull() ?: 0L
            val durationSec = durationMs / 1000.0
            val frameCount = if (durationMs > 0) count else 1
            val frames = ArrayList<String>(frameCount)
            for (i in 0 until frameCount) {
                val timeUs = if (durationMs > 0) {
                    (durationMs * 1000.0 * ((i + 0.5) / frameCount)).toLong()
                } else {
                    0L
                }
                var frame: Bitmap? = null
                try {
                    frame = if (Build.VERSION.SDK_INT >= 27) {
                        scaledVideoFrameApi27(retriever, timeUs, maxWidth)
                    } else {
                        legacyVideoFrame(retriever, timeUs, maxWidth)
                    }
                    if (frame == null) throw IllegalStateException("video frame decode failed")
                    frames.add(compressJpeg(frame))
                } finally {
                    frame?.recycle()
                }
            }
            if (frames.isEmpty()) throw IllegalStateException("no video frames decoded")
            return Pair(frames, durationSec)
        } finally {
            retriever.release()
        }
    }

    @TargetApi(27)
    private fun scaledVideoFrameApi27(retriever: MediaMetadataRetriever, timeUs: Long, maxWidth: Int): Bitmap? {
        return retriever.getScaledFrameAtTime(
            timeUs,
            MediaMetadataRetriever.OPTION_CLOSEST_SYNC,
            maxWidth,
            maxWidth,
        )
    }

    private fun legacyVideoFrame(retriever: MediaMetadataRetriever, timeUs: Long, maxWidth: Int): Bitmap? {
        val raw = retriever.getFrameAtTime(timeUs, MediaMetadataRetriever.OPTION_CLOSEST_SYNC) ?: return null
        val longest = maxOf(raw.width, raw.height)
        if (longest > maxWidth && longest > 0) {
            val scale = maxWidth.toDouble() / longest
            val w = maxOf(1, (raw.width * scale).toInt())
            val h = maxOf(1, (raw.height * scale).toInt())
            val scaled = Bitmap.createScaledBitmap(raw, w, h, true)
            if (scaled !== raw) raw.recycle()
            return scaled
        }
        return raw
    }

    private fun compressJpeg(bitmap: Bitmap): String {
        val out = ByteArrayOutputStream()
        if (!bitmap.compress(Bitmap.CompressFormat.JPEG, 78, out)) {
            throw IllegalStateException("jpeg encode failed")
        }
        return Base64.encodeToString(out.toByteArray(), Base64.NO_WRAP)
    }

    // MARK: - Export original media (stream to cache temp file, never base64)

    private fun exportMedia(args: JSONObject, reply: PluginReply) {
        val localId = args.optString("localId")
        val maxBytes = args.optLong("maxBytes", 256L * 1024L * 1024L)
        Thread {
            var tmp: File? = null
            try {
                val ctx = PluginHost.context
                val parsed = parseLocalId(localId) ?: throw IllegalArgumentException("invalid localId: $localId")
                val uri = contentUri(parsed.first, parsed.second)
                val resolver = ctx.contentResolver

                var displayName = ""
                var mimeType = if (parsed.first) "image/jpeg" else "video/mp4"
                var knownSize = -1L
                resolver.query(
                    uri,
                    arrayOf(COL_NAME, "mime_type", COL_SIZE),
                    null, null, null,
                )?.use { c ->
                    if (c.moveToFirst()) {
                        val iName = c.getColumnIndex(COL_NAME)
                        if (iName >= 0 && !c.isNull(iName)) displayName = c.getString(iName) ?: ""
                        val iMime = c.getColumnIndex("mime_type")
                        if (iMime >= 0 && !c.isNull(iMime)) {
                            val v = c.getString(iMime)
                            if (!v.isNullOrBlank()) mimeType = v
                        }
                        val iSize = c.getColumnIndex(COL_SIZE)
                        if (iSize >= 0 && !c.isNull(iSize)) knownSize = c.getLong(iSize)
                    }
                }
                if (knownSize > 0 && maxBytes > 0 && knownSize > maxBytes) {
                    throw IllegalArgumentException("media size $knownSize exceeds max bytes $maxBytes")
                }

                val dir = File(ctx.cacheDir, "md-export")
                if (!dir.exists()) dir.mkdirs()
                val cutoff = System.currentTimeMillis() - 30L * 60L * 1000L
                dir.listFiles()?.forEach { f ->
                    if (f.isFile && f.lastModified() < cutoff) f.delete()
                }

                val rawExt = if (displayName.contains('.')) {
                    displayName.substringAfterLast('.').lowercase().filter { it.isLetterOrDigit() }
                } else {
                    ""
                }
                val ext = if (rawExt.length in 1..10) {
                    ".$rawExt"
                } else if (mimeType.startsWith("video/")) {
                    ".mp4"
                } else {
                    ".jpg"
                }
                val file = File.createTempFile("media-", ext, dir)
                tmp = file
                val input = resolver.openInputStream(uri)
                    ?: throw IllegalStateException("cannot open input stream")
                var total = 0L
                val buf = ByteArray(64 * 1024)
                FileOutputStream(file).use { output ->
                    input.use { inp ->
                        while (true) {
                            val n = inp.read(buf)
                            if (n < 0) break
                            if (n == 0) continue
                            total += n
                            if (maxBytes > 0 && total > maxBytes) {
                                throw IllegalArgumentException("media size $total exceeds max bytes $maxBytes")
                            }
                            output.write(buf, 0, n)
                        }
                        output.flush()
                    }
                }

                val filename = if (displayName.isNotBlank()) displayName else file.name
                reply.success(
                    JSONObject()
                        .put("path", file.absolutePath)
                        .put("mimeType", mimeType)
                        .put("size", total)
                        .put("filename", filename),
                )
            } catch (e: Exception) {
                runCatching { tmp?.delete() }
                reply.failure(PluginFailure("ExportFailed", e.message ?: e.toString()))
            }
        }.start()
    }

    // MARK: - Move to system Trash

    private fun trashAssets(args: JSONObject, reply: PluginReply) {
        val raw = args.optJSONArray("localIds")
        val localIds = ArrayList<String>()
        if (raw != null) {
            for (i in 0 until raw.length()) localIds.add(raw.optString(i))
        }
        if (localIds.isEmpty()) {
            reply.success(JSONObject().put("outcomes", JSONArray()))
            return
        }
        // Keep every system request <= 200 URIs as a binder-transaction safety
        // net even when a caller bypasses Go's cleanup batching.
        val chunks = localIds.chunked(MAX_TRASH_BATCH)
        val merged = JSONArray()
        fun runChunk(index: Int) {
            if (index >= chunks.size) {
                reply.success(JSONObject().put("outcomes", merged))
                return
            }
            trashBatch(chunks[index]) { outcomes ->
                for (i in 0 until outcomes.length()) merged.put(outcomes.get(i))
                runChunk(index + 1)
            }
        }
        runChunk(0)
    }

    private fun trashBatch(localIds: List<String>, done: (JSONArray) -> Unit) {
        val valid = LinkedHashMap<String, Uri>()
        for (id in localIds) {
            val parsed = parseLocalId(id) ?: continue
            valid[id] = contentUri(parsed.first, parsed.second)
        }
        if (Build.VERSION.SDK_INT < 30) {
            done(outcomesFailed(
                localIds,
                valid.keys,
                "Android 11+ (API 30) is required to move items to the system trash",
            ))
            return
        }
        if (valid.isEmpty()) {
            done(outcomesFailed(localIds, emptySet(), "invalid localId"))
            return
        }
        val activity = PluginHost.activity
        if (activity == null) {
            done(outcomesFailed(localIds, valid.keys, "no active activity"))
            return
        }
        val pendingIntent = try {
            createTrashRequestApi30(PluginHost.context, valid.values.toList())
        } catch (e: Exception) {
            done(outcomesFailed(localIds, valid.keys, e.message ?: e.toString()))
            return
        }
        val fragment = TrashFragment()
        val tag = "mygo-photolib-trash-${System.nanoTime()}"
        var answered = false
        val validIds = valid.keys
        fragment.onResult = { resultCode ->
            if (!answered) {
                answered = true
                runCatching {
                    activity.fragmentManager.beginTransaction().remove(fragment).commitAllowingStateLoss()
                }
                val outcomes = JSONArray()
                for (id in localIds) {
                    val o = JSONObject().put("localId", id)
                    if (!validIds.contains(id)) {
                        o.put("status", "failed").put("error", "invalid localId")
                    } else if (resultCode == Activity.RESULT_CANCELED) {
                        o.put("status", "cancelled")
                    } else if (resultCode == Activity.RESULT_OK) {
                        o.put("status", "confirmed_deleted")
                    } else {
                        o.put("status", "failed").put("error", "system trash result code $resultCode")
                    }
                    outcomes.put(o)
                }
                done(outcomes)
            }
        }
        try {
            activity.fragmentManager.beginTransaction().add(fragment, tag).commitNowAllowingStateLoss()
            fragment.startWithSender(pendingIntent.intentSender, requestCode())
        } catch (e: Exception) {
            if (!answered) {
                answered = true
                runCatching {
                    activity.fragmentManager.beginTransaction().remove(fragment).commitAllowingStateLoss()
                }
                done(outcomesFailed(localIds, validIds, e.message ?: e.toString()))
            }
        }
    }

    @TargetApi(30)
    private fun createTrashRequestApi30(ctx: Context, uris: List<Uri>): android.app.PendingIntent {
        return MediaStore.createTrashRequest(ctx.contentResolver, uris, true)
    }

    private fun requestCode(): Int {
        val n = nextRequestCode.getAndIncrement()
        if (n > 0x7ffe) nextRequestCode.set(1)
        return (n % 0x7ffe) + 1
    }

    private fun outcomesFailed(
        localIds: List<String>,
        validIds: Set<String>,
        message: String,
    ): JSONArray {
        val arr = JSONArray()
        for (id in localIds) {
            val o = JSONObject().put("localId", id)
            if (!validIds.contains(id)) {
                o.put("status", "failed").put("error", "invalid localId")
            } else {
                o.put("status", "failed").put("error", message)
            }
            arr.put(o)
        }
        return arr
    }

    /**
     * Headless framework Fragment used to launch MediaStore.createTrashRequest's
     * IntentSender and receive its result through Activity.onActivityResult.
     */
    class TrashFragment : Fragment() {
        var onResult: ((Int) -> Unit)? = null
        private var pendingRequestCode: Int = -1

        fun startWithSender(sender: IntentSender, requestCode: Int) {
            pendingRequestCode = requestCode
            // Android SDK exposes only the 7-argument overload with options.
            startIntentSenderForResult(sender, requestCode, null, 0, 0, 0, null)
        }

        override fun onActivityResult(requestCode: Int, resultCode: Int, data: Intent?) {
            super.onActivityResult(requestCode, resultCode, data)
            if (requestCode == pendingRequestCode) {
                pendingRequestCode = -1
                onResult?.invoke(resultCode)
            }
        }
    }
}

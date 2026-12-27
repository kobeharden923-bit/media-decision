package dev.mygo

import android.Manifest
import android.annotation.TargetApi
import android.app.Activity
import android.app.Fragment
import android.content.ContentUris
import android.content.Context
import android.content.Intent
import android.content.res.AssetFileDescriptor
import android.content.IntentSender
import android.content.pm.PackageManager
import android.database.Cursor
import android.graphics.Bitmap
import android.graphics.BitmapFactory
import android.graphics.Matrix
import android.media.ExifInterface
import android.media.MediaMetadataRetriever
import android.net.ConnectivityManager
import android.net.NetworkCapabilities
import android.net.Uri
import android.os.Build
import android.os.Handler
import android.os.Looper
import android.os.PowerManager
import android.provider.MediaStore
import android.provider.Settings
import android.util.Base64
import android.util.Size
import android.view.WindowManager
import org.json.JSONArray
import org.json.JSONObject
import java.io.BufferedInputStream
import java.io.BufferedOutputStream
import java.io.ByteArrayOutputStream
import java.io.InputStream
import java.io.OutputStream
import java.net.InetAddress
import java.net.ServerSocket
import java.net.Socket
import java.security.SecureRandom
import java.util.concurrent.Executors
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
        private val streamLock = Any()
    }

    @Volatile
    private var mediaServerSocket: ServerSocket? = null

    @Volatile
    private var mediaServerEndpoint: JSONObject? = null
    @Volatile
    private var keepAwakeActive: Boolean = false
    private val mediaStreamExecutor = Executors.newFixedThreadPool(8)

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
            "getDeviceInfo" -> getDeviceInfo(reply)
            "listAlbums" -> listAlbums(reply)
            "scanAssets" -> scanAssets(args, reply)
            "getFrames" -> getFrames(args, reply)
            "startMediaServer" -> startMediaServer(args, reply)
            "trashAssets" -> trashAssets(args, reply)
            "setKeepAlive" -> setKeepAlive(args, reply)
            "getKeepAliveState" -> getKeepAliveState(reply)
            "requestIgnoreBatteryOptimizations" -> requestIgnoreBatteryOptimizations(reply)
            "checkNetworkPermission" -> checkNetworkPermission(args, reply)
            "openAppSettings" -> openAppSettings(reply)
            else -> reply.failure(PluginFailure("NoMethod", method))
        }
    }

    // MARK: - Background keep-alive & screen awake

    private fun applyKeepScreenOn(keepOn: Boolean) {
        val toggle = {
            val activity = PluginHost.activity
            val window = activity?.window
            if (window != null) {
                if (keepOn) {
                    window.addFlags(WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON)
                } else {
                    window.clearFlags(WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON)
                }
            }
            keepAwakeActive = keepOn
        }
        if (Looper.myLooper() == Looper.getMainLooper()) {
            toggle()
        } else {
            Handler(Looper.getMainLooper()).post { toggle() }
        }
    }

    private fun buildKeepAliveStateJson(forceAlive: Boolean? = null): JSONObject {
        val ctx = PluginHost.context
        val power = ctx.getSystemService(Context.POWER_SERVICE) as PowerManager
        val ignored = try {
            power.isIgnoringBatteryOptimizations(ctx.packageName)
        } catch (_: Exception) {
            false
        }
        val notificationGranted = if (Build.VERSION.SDK_INT >= 33) {
            granted(Manifest.permission.POST_NOTIFICATIONS)
        } else {
            true
        }
        val activity = PluginHost.activity
        val flags = activity?.window?.attributes?.flags ?: 0
        val windowAwake = (flags and WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON) != 0
        val alive = forceAlive ?: DecisionKeepAliveService.running
        return JSONObject()
            .put("keepAliveActive", alive)
            .put("keepAwakeActive", windowAwake || keepAwakeActive)
            .put("batteryOptimizationIgnored", ignored)
            .put("notificationGranted", notificationGranted)
    }

    private fun setKeepAlive(args: JSONObject, reply: PluginReply) {
        val enabled = args.optBoolean("enabled", false)
        val keepAwake = args.optBoolean("keepAwake", false)
        val title = args.optString("title", "").ifBlank { "Decision Studio 已连接 Hub" }
        val subtitle = args.optString("subtitle", "").ifBlank { "后台保持连接，支持电脑端原图浏览" }
        applyKeepScreenOn(keepAwake)
        if (enabled) {
            if (Build.VERSION.SDK_INT >= 33 && !granted(Manifest.permission.POST_NOTIFICATIONS)) {
                try {
                    PluginHost.requestPermissions(arrayOf(Manifest.permission.POST_NOTIFICATIONS)) { }
                } catch (_: Exception) {
                    // Non-blocking best-effort permission request.
                }
            }
            try {
                DecisionKeepAliveService.start(PluginHost.context, title, subtitle)
            } catch (e: SecurityException) {
                reply.failure(PluginFailure("KeepAliveFailed", e.message ?: "foreground service start denied"))
                return
            } catch (e: IllegalStateException) {
                reply.failure(PluginFailure("KeepAliveFailed", e.message ?: "foreground service start not allowed"))
                return
            } catch (e: Exception) {
                reply.failure(PluginFailure("KeepAliveFailed", e.message ?: e.toString()))
                return
            }
            reply.success(buildKeepAliveStateJson(forceAlive = true))
            return
        }
        DecisionKeepAliveService.stop(PluginHost.context)
        reply.success(buildKeepAliveStateJson(forceAlive = false))
    }

    private fun getKeepAliveState(reply: PluginReply) {
        reply.success(buildKeepAliveStateJson())
    }

    private fun requestIgnoreBatteryOptimizations(reply: PluginReply) {
        val ctx = PluginHost.context
        try {
            val power = ctx.getSystemService(Context.POWER_SERVICE) as PowerManager
            if (power.isIgnoringBatteryOptimizations(ctx.packageName)) {
                reply.success(JSONObject().put("ok", true).put("supported", true).put("ignored", true))
                return
            }
            val direct = Intent(
                Settings.ACTION_REQUEST_IGNORE_BATTERY_OPTIMIZATIONS,
                Uri.parse("package:${ctx.packageName}"),
            )
            if (tryStartSettingsIntent(direct)) {
                reply.success(JSONObject().put("ok", true).put("supported", true))
                return
            }
            val fallback = Intent(Settings.ACTION_IGNORE_BATTERY_OPTIMIZATION_SETTINGS)
            if (tryStartSettingsIntent(fallback)) {
                reply.success(JSONObject().put("ok", true).put("supported", true))
                return
            }
            reply.failure(PluginFailure("BatteryOptFailed", "no battery optimization settings activity available"))
        } catch (e: Exception) {
            reply.failure(PluginFailure("BatteryOptFailed", e.message ?: e.toString()))
        }
    }

    private fun tryStartSettingsIntent(intent: Intent): Boolean {
        return try {
            val activity = PluginHost.activity
            if (activity != null) {
                activity.startActivity(intent)
            } else {
                intent.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
                PluginHost.context.startActivity(intent)
            }
            true
        } catch (_: Exception) {
            false
        }
    }

    // MARK: - Network permission compatibility

    private fun checkNetworkPermission(args: JSONObject, reply: PluginReply) {
        val ctx = PluginHost.context
        var wifiConnected = false
        var pathSatisfied = false
        try {
            val cm = ctx.getSystemService(Context.CONNECTIVITY_SERVICE) as? ConnectivityManager
            val network = cm?.activeNetwork
            val caps = if (network != null) cm?.getNetworkCapabilities(network) else null
            if (caps != null) {
                val wifiTransport = caps.hasTransport(NetworkCapabilities.TRANSPORT_WIFI) ||
                    caps.hasTransport(NetworkCapabilities.TRANSPORT_ETHERNET)
                val hasInternet = caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET) ||
                    caps.hasTransport(NetworkCapabilities.TRANSPORT_CELLULAR)
                wifiConnected = wifiTransport
                pathSatisfied = wifiTransport || hasInternet
            }
        } catch (_: Exception) {
            // Permission or system service unavailable: report no Wi-Fi.
        }
        val ok = wifiConnected && pathSatisfied
        val status = if (ok) "ok" else "no_wifi"
        val detail = if (ok) "" else "当前未连接 Wi-Fi，请连接到与 Mac Hub 同一局域网的 WLAN"
        reply.success(
            JSONObject()
                .put("status", status)
                .put("cellularRestricted", false)
                .put("localNetworkDenied", false)
                .put("wifiConnected", wifiConnected)
                .put("pathSatisfied", pathSatisfied)
                .put("detail", detail),
        )
    }

    private fun openAppSettings(reply: PluginReply) {
        val ctx = PluginHost.context
        val detailIntent = Intent(
            Settings.ACTION_APPLICATION_DETAILS_SETTINGS,
            Uri.parse("package:${ctx.packageName}"),
        )
        if (tryStartSettingsIntent(detailIntent)) {
            reply.success(JSONObject().put("ok", true))
            return
        }
        val fallback = Intent(Settings.ACTION_SETTINGS)
        if (tryStartSettingsIntent(fallback)) {
            reply.success(JSONObject().put("ok", true))
            return
        }
        reply.failure(PluginFailure("OpenSettingsFailed", "no app settings activity available"))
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

    // MARK: - Device info

    private fun getDeviceInfo(reply: PluginReply) {
        val model = Build.MODEL.orEmpty().trim()
        val manufacturer = Build.MANUFACTURER.orEmpty().trim()
        val brand = Build.BRAND.orEmpty().trim()
        val preferred = brand.ifEmpty { manufacturer }
        val startsWithKnownPrefix =
            (brand.isNotEmpty() && model.startsWith(brand, ignoreCase = true)) ||
                (manufacturer.isNotEmpty() && model.startsWith(manufacturer, ignoreCase = true))
        val combined = listOf(preferred, model).filter { it.isNotEmpty() }.joinToString(" ")
        val name = when {
            model.isNotEmpty() && startsWithKnownPrefix -> model
            combined.isNotEmpty() -> combined
            else -> "Android 手机"
        }
        reply.success(
            JSONObject()
                .put("name", name)
                .put("model", model)
                .put("manufacturer", manufacturer)
                .put("platform", "android")
        )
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
            if (Build.VERSION.SDK_INT >= 29) {
                val thumb = loadThumbnailApi29(ctx, uri, maxWidth)
                val thumbLongest = maxOf(thumb.width, thumb.height)
                val minAcceptable = maxOf(64, (maxWidth * 0.6).toInt())
                var useFallback = false
                if (thumbLongest < minAcceptable) {
                    val bounds = BitmapFactory.Options().apply { inJustDecodeBounds = true }
                    try {
                        ctx.contentResolver.openInputStream(uri)?.use {
                            BitmapFactory.decodeStream(it, null, bounds)
                        }
                    } catch (_: Exception) {
                        // If original dimensions cannot be probed keep the thumbnail.
                    }
                    val originalLongest = maxOf(bounds.outWidth, bounds.outHeight)
                    if (originalLongest > thumbLongest) {
                        useFallback = true
                    }
                }
                if (useFallback) {
                    thumb.recycle()
                    bitmap = decodeSampledBitmap(ctx, uri, maxWidth)
                } else {
                    bitmap = thumb
                }
            } else {
                bitmap = decodeSampledBitmap(ctx, uri, maxWidth)
            }
            return compressJpeg(bitmap ?: throw IllegalStateException("image unavailable"))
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
        var orientation = ExifInterface.ORIENTATION_NORMAL
        try {
            resolver.openInputStream(uri)?.use { input ->
                val exif = ExifInterface(input)
                orientation = exif.getAttributeInt(
                    ExifInterface.TAG_ORIENTATION,
                    ExifInterface.ORIENTATION_NORMAL,
                )
            }
        } catch (_: Exception) {
            // PNG/WebP or streams without EXIF metadata fall back to normal orientation.
            orientation = ExifInterface.ORIENTATION_NORMAL
        }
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
        var result = decoded
        val longest = maxOf(decoded.width, decoded.height)
        if (longest > maxWidth && longest > 0) {
            val scale = maxWidth.toDouble() / longest
            val w = maxOf(1, (decoded.width * scale).toInt())
            val h = maxOf(1, (decoded.height * scale).toInt())
            val scaled = Bitmap.createScaledBitmap(decoded, w, h, true)
            if (scaled !== decoded) decoded.recycle()
            result = scaled
        }
        return applyExifOrientation(result, orientation)
    }

    private fun applyExifOrientation(bitmap: Bitmap, orientation: Int): Bitmap {
        val matrix = Matrix()
        when (orientation) {
            ExifInterface.ORIENTATION_ROTATE_90 -> matrix.setRotate(90f)
            ExifInterface.ORIENTATION_ROTATE_180 -> matrix.setRotate(180f)
            ExifInterface.ORIENTATION_ROTATE_270 -> matrix.setRotate(270f)
            ExifInterface.ORIENTATION_FLIP_HORIZONTAL -> matrix.setScale(-1f, 1f)
            ExifInterface.ORIENTATION_FLIP_VERTICAL -> matrix.setScale(1f, -1f)
            ExifInterface.ORIENTATION_TRANSPOSE -> {
                matrix.setRotate(90f)
                matrix.postScale(-1f, 1f)
            }
            ExifInterface.ORIENTATION_TRANSVERSE -> {
                matrix.setRotate(270f)
                matrix.postScale(-1f, 1f)
            }
            else -> return bitmap
        }
        val transformed = Bitmap.createBitmap(bitmap, 0, 0, bitmap.width, bitmap.height, matrix, true)
        if (transformed !== bitmap) bitmap.recycle()
        return transformed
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

    // MARK: - Local loopback original media streaming server

    private fun startMediaServer(args: JSONObject, reply: PluginReply) {
        val forceRestart = args.optBoolean("forceRestart", false)
        synchronized(streamLock) {
            val existingSocket = mediaServerSocket
            if (!forceRestart && existingSocket != null && !existingSocket.isClosed) {
                mediaServerEndpoint?.let {
                    reply.success(it)
                    return
                }
            }
            if (existingSocket != null) {
                try { existingSocket.close() } catch (_: Exception) {}
                mediaServerSocket = null
                mediaServerEndpoint = null
            }
            try {
                val server = ServerSocket(0, 32, InetAddress.getByName("127.0.0.1"))
                val tokenBytes = ByteArray(16)
                SecureRandom().nextBytes(tokenBytes)
                val token = tokenBytes.joinToString("") { "%02x".format(it) }
                val endpoint = JSONObject()
                    .put("baseUrl", "http://127.0.0.1:${server.localPort}")
                    .put("token", token)
                mediaServerSocket = server
                mediaServerEndpoint = endpoint
                Thread {
                    while (!server.isClosed) {
                        try {
                            val socket = server.accept()
                            mediaStreamExecutor.execute { handleMediaStreamSocket(socket, token) }
                        } catch (e: Exception) {
                            if (server.isClosed) break
                        }
                    }
                }.start()
                reply.success(endpoint)
            } catch (e: Exception) {
                reply.failure(PluginFailure("MediaServerFailed", e.message ?: e.toString()))
            }
        }
    }

    private fun handleMediaStreamSocket(socket: Socket, token: String) {
        try {
            socket.soTimeout = 15000
            socket.use { sock ->
                val input = BufferedInputStream(sock.getInputStream())
                val output = BufferedOutputStream(sock.getOutputStream())
                val requestLine = readHttpLine(input)
                if (requestLine.isNullOrBlank()) {
                    writeEmptyResponse(output, 400, "Bad Request")
                    return
                }
                val parts = requestLine.split(" ")
                if (parts.size < 2) {
                    writeEmptyResponse(output, 400, "Bad Request")
                    return
                }
                val method = parts[0].uppercase()
                val target = parts[1]
                val headers = HashMap<String, String>()
                while (true) {
                    val line = readHttpLine(input) ?: break
                    if (line.isEmpty()) break
                    val idx = line.indexOf(':')
                    if (idx > 0) {
                        headers[line.substring(0, idx).trim().lowercase()] =
                            line.substring(idx + 1).trim()
                    }
                }
                val uri = Uri.parse("http://127.0.0.1$target")
                val headerToken = headers["x-stream-token"] ?: ""
                val queryToken = uri.getQueryParameter("token") ?: ""
                if (headerToken != token && queryToken != token) {
                    writeEmptyResponse(output, 403, "Forbidden")
                    return
                }
                if (method != "GET" && method != "HEAD") {
                    writeEmptyResponse(output, 405, "Method Not Allowed")
                    return
                }
                if (uri.path != "/media") {
                    writeEmptyResponse(output, 404, "Not Found")
                    return
                }
                val localId = uri.getQueryParameter("localId") ?: ""
                val parsed = parseLocalId(localId)
                if (parsed == null) {
                    writeEmptyResponse(output, 400, "Invalid localId")
                    return
                }
                val contentUri = contentUri(parsed.first, parsed.second)
                val resolver = PluginHost.context.contentResolver
                var mimeType = if (parsed.first) "image/jpeg" else "video/mp4"
                var querySize = -1L
                resolver.query(
                    contentUri,
                    arrayOf(COL_NAME, "mime_type", COL_SIZE),
                    null, null, null,
                )?.use { c ->
                    if (c.moveToFirst()) {
                        val iMime = c.getColumnIndex("mime_type")
                        if (iMime >= 0 && !c.isNull(iMime)) {
                            val v = c.getString(iMime)
                            if (!v.isNullOrBlank()) mimeType = v
                        }
                        val iSize = c.getColumnIndex(COL_SIZE)
                        if (iSize >= 0 && !c.isNull(iSize)) querySize = c.getLong(iSize)
                    }
                }
                val afd: AssetFileDescriptor? = resolver.openAssetFileDescriptor(contentUri, "r")
                if (afd == null) {
                    writeEmptyResponse(output, 404, "Not Found")
                    return
                }
                try {
                    var totalSize = -1L
                    if (afd.length >= 0) {
                        totalSize = afd.length
                    } else if (afd.parcelFileDescriptor.statSize >= 0) {
                        totalSize = afd.parcelFileDescriptor.statSize
                    } else if (querySize >= 0) {
                        totalSize = querySize
                    }
                    if (totalSize < 0) totalSize = 0
                    var status = 200
                    var start = 0L
                    var end = if (totalSize > 0) totalSize - 1 else 0L
                    var contentRange = ""
                    val rangeHeader = headers["range"]
                    if (!rangeHeader.isNullOrBlank()) {
                        val range = parseRangeHeader(rangeHeader, totalSize)
                        if (range == null) {
                            val resp = "HTTP/1.1 416 Range Not Satisfiable\r\n" +
                                "Access-Control-Allow-Origin: *\r\n" +
                                "Content-Range: bytes */$totalSize\r\n" +
                                "Connection: close\r\n\r\n"
                            output.write(resp.toByteArray())
                            output.flush()
                            return
                        }
                        status = 206
                        start = range.first
                        end = range.second
                        contentRange = "bytes $start-$end/$totalSize"
                    }
                    val contentLen = if (totalSize <= 0) 0L else (end - start + 1)
                    val sb = StringBuilder()
                    sb.append("HTTP/1.1 ")
                    sb.append(if (status == 206) "206 Partial Content" else "200 OK")
                    sb.append("\r\n")
                    sb.append("Content-Type: $mimeType\r\n")
                    sb.append("Access-Control-Allow-Origin: *\r\n")
                    sb.append("Accept-Ranges: bytes\r\n")
                    sb.append("Content-Length: $contentLen\r\n")
                    if (contentRange.isNotEmpty()) sb.append("Content-Range: $contentRange\r\n")
                    sb.append("Connection: close\r\n\r\n")
                    output.write(sb.toString().toByteArray())
                    output.flush()
                    if (method == "HEAD" || contentLen <= 0) return
                    val fis = afd.createInputStream()
                    try {
                        val targetPos = afd.startOffset + start
                        try {
                            fis.channel.position(targetPos)
                        } catch (e: Exception) {
                            var remaining = start
                            val discard = ByteArray(64 * 1024)
                            while (remaining > 0) {
                                val skipped = fis.skip(remaining)
                                if (skipped > 0) {
                                    remaining -= skipped
                                    continue
                                }
                                val want = minOf(discard.size.toLong(), remaining).toInt()
                                val n = fis.read(discard, 0, want)
                                if (n < 0) break
                                if (n > 0) remaining -= n.toLong()
                            }
                        }
                        val buf = ByteArray(64 * 1024)
                        var remaining = contentLen
                        while (remaining > 0) {
                            val want = minOf(buf.size.toLong(), remaining).toInt()
                            val n = fis.read(buf, 0, want)
                            if (n <= 0) break
                            output.write(buf, 0, n)
                            output.flush()
                            remaining -= n.toLong()
                        }
                    } finally {
                        runCatching { fis.close() }
                    }
                } finally {
                    runCatching { afd.close() }
                }
            }
        } catch (e: Exception) {
            runCatching { socket.close() }
        }
    }

    private fun parseRangeHeader(header: String, totalSize: Long): Pair<Long, Long>? {
        val h = header.trim()
        if (!h.startsWith("bytes=") || totalSize <= 0) return null
        val spec = h.substring(6).trim()
        if (spec.contains(',')) return null
        val dash = spec.indexOf('-')
        if (dash < 0) return null
        val startPart = spec.substring(0, dash).trim()
        val endPart = spec.substring(dash + 1).trim()
        var start: Long
        var end: Long
        if (startPart.isEmpty()) {
            if (endPart.isEmpty()) return null
            val suffix = endPart.toLongOrNull() ?: return null
            if (suffix <= 0) return null
            start = maxOf(0L, totalSize - suffix)
            end = totalSize - 1
        } else {
            start = startPart.toLongOrNull() ?: return null
            if (start < 0 || start >= totalSize) return null
            end = if (endPart.isEmpty()) totalSize - 1 else (endPart.toLongOrNull() ?: return null)
            if (end < start) return null
            if (end >= totalSize) end = totalSize - 1
        }
        return Pair(start, end)
    }

    private fun readHttpLine(input: InputStream): String? {
        val sb = StringBuilder()
        var prev = -1
        while (true) {
            val b = input.read()
            if (b < 0) return if (sb.isEmpty()) null else sb.toString()
            if (b == '\n'.code) {
                if (prev == '\r'.code && sb.isNotEmpty()) sb.setLength(sb.length - 1)
                return sb.toString()
            }
            sb.append(b.toChar())
            prev = b
            if (sb.length > 8192) return sb.toString()
        }
    }

    private fun writeEmptyResponse(output: OutputStream, status: Int, reason: String) {
        val resp = "HTTP/1.1 $status $reason\r\nAccess-Control-Allow-Origin: *\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"
        output.write(resp.toByteArray())
        output.flush()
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

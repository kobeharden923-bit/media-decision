package dev.mygo

import android.annotation.TargetApi
import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.Context
import android.content.Intent
import android.content.pm.ServiceInfo
import android.net.wifi.WifiManager
import android.os.Build
import android.os.IBinder
import android.os.PowerManager

/**
 * Foreground dataSync service that keeps the mobile bridge reachable while the
 * app is backgrounded or the screen is locked. Holds a partial WakeLock and a
 * WifiLock with a 6-hour safety timeout; API 35+ dataSync timeout is handled by
 * releasing locks and stopping gracefully.
 */
class DecisionKeepAliveService : Service() {
    companion object {
        const val CHANNEL_ID = "decision_studio_keepalive"
        const val NOTIF_ID = 47001
        const val EXTRA_TITLE = "decision_keepalive_title"
        const val EXTRA_SUBTITLE = "decision_keepalive_subtitle"
        private const val WAKE_LOCK_TIMEOUT_MS = 6 * 60 * 60 * 1000L

        @Volatile
        var running: Boolean = false
            private set

        @Volatile
        private var lastTitle: String = ""

        @Volatile
        private var lastSubtitle: String = ""

        fun start(context: Context, title: String, subtitle: String) {
            if (running && lastTitle == title && lastSubtitle == subtitle) {
                return
            }
            val intent = Intent(context, DecisionKeepAliveService::class.java).apply {
                putExtra(EXTRA_TITLE, title)
                putExtra(EXTRA_SUBTITLE, subtitle)
            }
            context.startForegroundService(intent)
            lastTitle = title
            lastSubtitle = subtitle
        }

        fun stop(context: Context) {
            if (!running && lastTitle.isEmpty()) {
                return
            }
            lastTitle = ""
            lastSubtitle = ""
            try {
                context.stopService(Intent(context, DecisionKeepAliveService::class.java))
            } catch (_: Exception) {
                // Ignore stop failures during teardown.
            }
        }
    }

    private var wakeLock: PowerManager.WakeLock? = null
    private var wifiLock: WifiManager.WifiLock? = null

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onCreate() {
        super.onCreate()
        ensureChannel()
        running = true
        acquireLocks()
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        val title = intent?.getStringExtra(EXTRA_TITLE)?.takeIf { it.isNotBlank() }
            ?: "Decision Studio 已连接 Hub"
        val subtitle = intent?.getStringExtra(EXTRA_SUBTITLE)?.takeIf { it.isNotBlank() }
            ?: "后台保持连接，支持电脑端原图浏览"
        val notification = buildNotification(title, subtitle)
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q) {
            startForeground(NOTIF_ID, notification, ServiceInfo.FOREGROUND_SERVICE_TYPE_DATA_SYNC)
        } else {
            startForeground(NOTIF_ID, notification)
        }
        acquireLocks()
        return START_STICKY
    }

    @TargetApi(35)
    override fun onTimeout(startId: Int, fgsType: Int) {
        // Android 15+ dataSync 6-hour quota: release locks and stop gracefully
        // so the system does not raise RemoteServiceException.
        releaseLocks()
        running = false
        lastTitle = ""
        lastSubtitle = ""
        try { stopForeground(STOP_FOREGROUND_REMOVE) } catch (_: Exception) {}
        stopSelf()
    }

    override fun onDestroy() {
        running = false
        lastTitle = ""
        lastSubtitle = ""
        releaseLocks()
        super.onDestroy()
    }

    private fun ensureChannel() {
        val manager = getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
        if (manager.getNotificationChannel(CHANNEL_ID) != null) {
            return
        }
        val channel = NotificationChannel(
            CHANNEL_ID,
            "后台保活",
            NotificationManager.IMPORTANCE_LOW,
        )
        channel.description = "保持与电脑端 Decision Hub 的连接"
        channel.setSound(null, null)
        channel.enableVibration(false)
        channel.setShowBadge(false)
        manager.createNotificationChannel(channel)
    }

    private fun buildNotification(title: String, subtitle: String): Notification {
        val launchIntent = Intent(this, MyGoActivity::class.java).apply {
            flags = Intent.FLAG_ACTIVITY_SINGLE_TOP or Intent.FLAG_ACTIVITY_CLEAR_TOP
        }
        val contentIntent = PendingIntent.getActivity(
            this,
            0,
            launchIntent,
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
        )
        val icon = if (applicationInfo.icon != 0) applicationInfo.icon else android.R.drawable.ic_dialog_info
        return Notification.Builder(this, CHANNEL_ID)
            .setContentTitle(title)
            .setContentText(subtitle)
            .setSmallIcon(icon)
            .setOngoing(true)
            .setOnlyAlertOnce(true)
            .setCategory(Notification.CATEGORY_SERVICE)
            .setContentIntent(contentIntent)
            .build()
    }

    private fun acquireLocks() {
        if (wakeLock == null) {
            try {
                val pm = applicationContext.getSystemService(Context.POWER_SERVICE) as PowerManager
                val lock = pm.newWakeLock(
                    PowerManager.PARTIAL_WAKE_LOCK,
                    "DecisionStudio:KeepAlive",
                )
                lock.setReferenceCounted(false)
                lock.acquire(WAKE_LOCK_TIMEOUT_MS)
                wakeLock = lock
            } catch (_: Exception) {
                wakeLock = null
            }
        }
        if (wifiLock == null) {
            try {
                val wm = applicationContext.getSystemService(Context.WIFI_SERVICE) as WifiManager
                val mode = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q) {
                    WifiManager.WIFI_MODE_FULL_LOW_LATENCY
                } else {
                    @Suppress("DEPRECATION")
                    WifiManager.WIFI_MODE_FULL_HIGH_PERF
                }
                val lock = wm.createWifiLock(mode, "DecisionStudio:KeepAliveWifi")
                lock.setReferenceCounted(false)
                lock.acquire()
                wifiLock = lock
            } catch (_: Exception) {
                wifiLock = null
            }
        }
    }

    private fun releaseLocks() {
        val wl = wakeLock
        wakeLock = null
        try {
            if (wl != null && wl.isHeld) wl.release()
        } catch (_: Exception) {
        }
        val wf = wifiLock
        wifiLock = null
        try {
            if (wf != null && wf.isHeld) wf.release()
        } catch (_: Exception) {
        }
    }
}

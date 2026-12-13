package dev.gaurish.outlinelite.transfer

import android.app.Notification
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.Context
import android.content.Intent
import android.os.Build
import android.os.IBinder
import android.util.Log
import androidx.core.app.NotificationCompat
import androidx.core.content.ContextCompat
import dev.gaurish.outlinelite.MainActivity
import dev.gaurish.outlinelite.R
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow

/**
 * Keeps the cluster link alive while the VPN is off.
 *
 * The transfer, clipboard, camera and notification paths all live in this
 * process, so an ordinary background process would be frozen or killed and the
 * peer plane would silently drop. This service exists only for that lifetime:
 * it holds no policy of its own and no sockets of its own, it just gives
 * [RelayManager] a foreground process to run in while [ClusterLinkPolicy]
 * says the link is carried outside the tunnel.
 *
 * The VPN service keeps ownership whenever the tunnel is up; [sync] is called
 * from both sides so exactly one of them is running.
 */
class ClusterService : Service() {

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onCreate() {
        super.onCreate()
        ensureChannel()
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        // Every start, including the one that only asks the service to go
        // away, must discharge the startForeground() obligation that
        // startForegroundService() created. Skipping it for a stop is what
        // turned a policy flap into ForegroundServiceDidNotStartInTime and
        // killed the process.
        startForegroundCompat()
        running = true
        _running.value = true
        if (intent?.action == ACTION_STOP) {
            running = false
            _running.value = false
            stopSelfSafely()
            return START_NOT_STICKY
        }
        // Idempotent: RelayManager owns the socket and re-reads the policy.
        RelayManager.start(this)
        return START_STICKY
    }

    override fun onDestroy() {
        running = false
        _running.value = false
        Log.i(TAG, "Cluster service stopping")
        super.onDestroy()
    }

    private fun startForegroundCompat() {
        // The manifest declares specialUse; from API 34 the two-argument call
        // adopts that type, and older releases ignore it.
        startForeground(NOTIFICATION_ID, buildNotification())
    }

    private fun ensureChannel() {
        NotificationChannels.ensureChannel(
            this,
            CHANNEL,
            getString(R.string.cluster_channel_name),
            NotificationManager.IMPORTANCE_LOW,
        )
    }

    private fun buildNotification(): Notification = buildLinkNotification(this)


    private fun stopSelfSafely() {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.N) {
            stopForeground(STOP_FOREGROUND_REMOVE)
        } else {
            @Suppress("DEPRECATION")
            stopForeground(true)
        }
        stopSelf()
    }

    companion object {
        private const val TAG = "ClusterService"
        private const val CHANNEL = "cluster_link"
        private const val NOTIFICATION_ID = 0x6A3
        private const val STATE_GROUP = "gaur_state"
        private const val ACTION_START = "dev.gaurish.outlinelite.action.START_CLUSTER"
        private const val ACTION_STOP = "dev.gaurish.outlinelite.action.STOP_CLUSTER"

        /**
         * Repaints the ongoing notification after a phase change.
         *
         * The notification is the one surface a user sees without opening the
         * app, so the link's actual state belongs there: "online, two devices,
         * up 14m" or "reconnecting, 3 drops so far". Before this it always
         * said the same sentence, which meant a phone that had been dropping
         * all evening looked identical to a healthy one.
         */
        fun refreshStatus(context: Context) {
            if (!running) return
            runCatching {
                context.getSystemService(NotificationManager::class.java)
                    ?.notify(NOTIFICATION_ID, buildLinkNotification(context))
            }
        }

        private fun buildLinkNotification(context: Context): Notification {
            val contentIntent = PendingIntent.getActivity(
                context,
                0,
                Intent(context, MainActivity::class.java),
                PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT,
            )
            // The live state when there is one, the static promise otherwise.
            val body = RelayManager.linkHealthLine()
                ?: context.getString(R.string.cluster_link_body)
            val builder = NotificationCompat.Builder(context, CHANNEL)
                .setSmallIcon(R.drawable.ic_key)
                .setContentTitle(context.getString(R.string.cluster_link_title))
                .setContentText(body)
            .setOngoing(true)
            .setOnlyAlertOnce(true)
            .setShowWhen(false)
            .setCategory(NotificationCompat.CATEGORY_SERVICE)
            // Grouped with the tunnel notification so a phone that is both
            // connected and sharing shows one group, not two strangers.
            .setGroup(STATE_GROUP)
            .setContentIntent(contentIntent)
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
                builder.setChannelId(CHANNEL)
            }
            return builder.build()
        }

        /** Whether a service instance is up; guards start/stop churn. */
        @Volatile
        private var running = false

        /**
         * The same fact as [running], observable.
         *
         * A service record can disappear while the process lives on: the
         * system prunes it, or a notification listener keeps the process
         * resident. Nothing re-evaluates the link policy when that happens,
         * because the policy's inputs did not change, so the peer plane would
         * sit down until the user touched something. RelayManager watches this
         * and re-arms the service instead.
         */
        private val _running = MutableStateFlow(false)
        internal val runningFlow: StateFlow<Boolean> = _running.asStateFlow()

        /**
         * Brings the service in line with the link owner. Called by the relay
         * monitor on every policy change, so the service never outlives the
         * condition that justified it.
         */
        /**
         * Brings the service in line with the link owner.
         *
         * Both directions go through startForegroundService, and the service
         * calls startForeground() before honouring a stop. Calling stopService
         * on a start that has not reached onStartCommand yet leaves Android
         * holding an unfulfilled foreground obligation, which it answers by
         * killing the process. The [running] flag keeps a settled state from
         * spawning a fresh intent on every policy tick.
         */
        fun sync(context: Context, active: Boolean) {
            val app = context.applicationContext
            if (active == running) return
            val action = if (active) ACTION_START else ACTION_STOP
            val intent = Intent(app, ClusterService::class.java).setAction(action)
            runCatching { ContextCompat.startForegroundService(app, intent) }
                .onFailure {
                    // Background start restrictions: the link still works
                    // while the process lives, it just loses the guarantee
                    // that Android keeps it alive.
                    Log.w(TAG, "Could not start cluster service: ${it.message}")
                }
            if (!active) running = false
        }
    }
}

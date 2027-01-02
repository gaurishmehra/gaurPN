package dev.gaurish.outlinelite.transfer

import android.app.Notification
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import androidx.core.app.NotificationCompat
import androidx.core.app.NotificationManagerCompat
import dev.gaurish.outlinelite.MainActivity
import dev.gaurish.outlinelite.R
import dev.gaurish.outlinelite.ScreenConsentActivity
import java.util.concurrent.atomic.AtomicInteger

/**
 * Camera-stream surfaces: high-priority request prompts and the ongoing
 * streaming notification. Camera prompts keep Accept/Decline broadcasts; the
 * tap supplies the Android 14+ foreground-service interaction. Screen prompts
 * instead open the system MediaProjection consent directly and retain only a
 * Decline action, so there is no second app-level approval. The request's own
 * 120 s expiry is enforced with setTimeoutAfter. The stream notification
 * carries Stop; the service owns startForeground / stopForeground.
 *
 * The prompt is private on the lock screen: the requester's name is visible
 * only after unlock.
 */
internal object CameraRequestNotifications {

    const val PROMPT_CHANNEL_ID = "camera_requests"
    const val STREAM_CHANNEL_ID = "camera_stream"
    const val ACTION_ACCEPT = "dev.gaurish.outlinelite.CAMERA_ACCEPT"
    const val ACTION_DECLINE = "dev.gaurish.outlinelite.CAMERA_DECLINE"
    const val ACTION_STOP = "dev.gaurish.outlinelite.CAMERA_STOP"
    const val EXTRA_REQUEST_ID = "camera_request_id"

    /** Set on camera notification content intents to open the preview screen. */
    const val EXTRA_ROUTE_CAMERA = "camera_route_preview"

    /**
     * PendingIntent identity ignores extras, so two live prompts that hash to
     * the same request code could collide. A monotonic sequence keeps every
     * pair of actions distinct for the life of the process.
     */
    private val requestCodes = AtomicInteger(0)

    private fun nextRequestCode(): Int = requestCodes.incrementAndGet() and 0x7fffffff

    /** Notification id of the streaming foreground service. */
    const val STREAM_NOTIFICATION_ID = 4042

    /** Posts the request entry point. False when notifications are blocked. */
    fun showPrompt(context: Context, request: RequestEnvelope, notifId: Int): Boolean {
        return runCatching {
            NotificationChannels.ensureChannel(
                context,
                PROMPT_CHANNEL_ID,
                context.getString(R.string.camera_channel_requests),
                NotificationManager.IMPORTANCE_HIGH,
                description = "Accept or decline live camera requests from trusted cluster devices",
            )
            val manager = NotificationManagerCompat.from(context)
            if (!manager.areNotificationsEnabled()) return@runCatching false
            val channel = context.getSystemService(NotificationManager::class.java)
                ?.getNotificationChannel(PROMPT_CHANNEL_ID)
            if (channel != null && channel.importance == NotificationManager.IMPORTANCE_NONE) {
                return@runCatching false
            }

            val label = requesterLabel(request.requesterName, request.trustId)
            val title = if (request.kind == RequestKind.SCREEN) {
                R.string.screen_prompt_title
            } else {
                R.string.camera_prompt_title
            }
            val body = if (request.kind == RequestKind.SCREEN) {
                context.getString(R.string.screen_prompt_body, label)
            } else {
                context.getString(R.string.camera_prompt_body, label)
            }
            val publicText = if (request.kind == RequestKind.SCREEN) {
                context.getString(R.string.screen_prompt_public)
            } else {
                context.getString(R.string.camera_prompt_public)
            }
            val screen = request.kind == RequestKind.SCREEN
            val accept = if (screen) {
                null
            } else {
                action(context, request.requestId, ACTION_ACCEPT, nextRequestCode())
            }
            val decline = action(context, request.requestId, ACTION_DECLINE, nextRequestCode())
            val content = if (screen) {
                screenConsentIntent(context, request, notifId)
            } else {
                contentIntent(context, nextRequestCode())
            }
            val publicVersion = NotificationCompat.Builder(context, PROMPT_CHANNEL_ID)
                .setSmallIcon(R.drawable.ic_key)
                .setContentTitle(context.getString(title))
                .setContentText(publicText)
                .build()

            val builder = NotificationCompat.Builder(context, PROMPT_CHANNEL_ID)
                .setSmallIcon(R.drawable.ic_key)
                .setContentTitle(context.getString(title))
                .setContentText(body)
                .setStyle(NotificationCompat.BigTextStyle().bigText(body))
                .setContentIntent(content)
                .setPriority(NotificationCompat.PRIORITY_HIGH)
                .setCategory(NotificationCompat.CATEGORY_CALL)
                .setVisibility(NotificationCompat.VISIBILITY_PRIVATE)
                .setPublicVersion(publicVersion)
                .setOnlyAlertOnce(true)
                .setAutoCancel(true)
                .setLocalOnly(true)
                .setTimeoutAfter(
                    (request.expiresTs - System.currentTimeMillis()).coerceAtLeast(1_000L),
                )
            if (accept != null) {
                builder.addAction(0, context.getString(R.string.camera_action_accept), accept)
            }
            builder.addAction(0, context.getString(R.string.camera_action_decline), decline)
            manager.notify(notifId, builder.build())
            true
        }.getOrDefault(false)
    }

    fun cancelPrompt(context: Context, notifId: Int) {
        runCatching { NotificationManagerCompat.from(context).cancel(notifId) }
    }

    /**
     * The ongoing streaming notification. Built here so both channels live in
     * one place; the service posts it via startForeground with the camera
     * foreground-service type.
     */
    fun buildStreamNotification(context: Context, requesterName: String, screenShare: Boolean = false): Notification {
        NotificationChannels.ensureChannel(
            context,
            STREAM_CHANNEL_ID,
            context.getString(R.string.camera_channel_stream),
            NotificationManager.IMPORTANCE_LOW,
            description = "Shown while a trusted device is viewing this phone's camera",
        )
        val contentIntent = contentIntent(context, 0)
        val stop = PendingIntent.getBroadcast(
            context,
            nextRequestCode(),
            Intent(context, CameraActionReceiver::class.java).apply {
                action = ACTION_STOP
            },
            PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT,
        )
        val title = if (screenShare) R.string.screen_stream_title else R.string.camera_stream_title
        val body = if (screenShare) R.string.screen_stream_body else R.string.camera_stream_body
        return NotificationCompat.Builder(context, STREAM_CHANNEL_ID)
            .setSmallIcon(R.drawable.ic_key)
            .setContentTitle(context.getString(title))
            .setContentText(
                context.getString(
                    body,
                    singleLineDisplayName(requesterName),
                ),
            )
            .setContentIntent(contentIntent)
            .setOngoing(true)
            .setOnlyAlertOnce(true)
            .setCategory(NotificationCompat.CATEGORY_SERVICE)
            .setLocalOnly(true)
            .addAction(0, context.getString(R.string.camera_action_stop), stop)
            .build()
    }

    /** Screen notifications open the OS consent dialog, not another app Accept. */
    private fun screenConsentIntent(
        context: Context,
        request: RequestEnvelope,
        notifId: Int,
    ): PendingIntent = PendingIntent.getActivity(
        context,
        notifId,
        ScreenConsentActivity.intent(context, request, notifId),
        PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT,
    )

    /**
     * Opens the preview screen on a notification tap, so the prompt or the
     * live controls are one tap away. PendingIntent identity ignores
     * extras, so the prompt notification uses a fresh request code like its
     * actions; the stream notification keeps its stable one.
     */
    private fun contentIntent(context: Context, requestCode: Int): PendingIntent =
        PendingIntent.getActivity(
            context,
            requestCode,
            Intent(context, MainActivity::class.java).apply {
                flags = Intent.FLAG_ACTIVITY_SINGLE_TOP
                putExtra(EXTRA_ROUTE_CAMERA, true)
            },
            PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT,
        )

    private fun action(
        context: Context,
        requestId: String,
        action: String,
        requestCode: Int,
    ): PendingIntent {
        val intent = Intent(context, CameraActionReceiver::class.java).apply {
            this.action = action
            putExtra(EXTRA_REQUEST_ID, requestId)
        }
        return PendingIntent.getBroadcast(
            context,
            requestCode,
            intent,
            PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT,
        )
    }
}

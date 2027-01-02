package dev.gaurish.outlinelite

import android.content.Context
import android.content.Intent
import android.media.projection.MediaProjectionManager
import android.os.Bundle
import androidx.activity.ComponentActivity
import androidx.activity.result.contract.ActivityResultContracts
import androidx.lifecycle.lifecycleScope
import dev.gaurish.outlinelite.transfer.DeclineReason
import dev.gaurish.outlinelite.transfer.RelayManager
import dev.gaurish.outlinelite.transfer.RequestCodec
import dev.gaurish.outlinelite.transfer.RequestEnvelope
import dev.gaurish.outlinelite.transfer.RequestKind
import kotlinx.coroutines.launch

/** Obtains the per-session MediaProjection grant required for screen capture. */
class ScreenConsentActivity : ComponentActivity() {

    private var request: RequestEnvelope? = null
    private var notifId = 0

    private val consentLauncher = registerForActivityResult(
        ActivityResultContracts.StartActivityForResult(),
    ) { result ->
        val current = request ?: return@registerForActivityResult
        if (result.resultCode == RESULT_OK && result.data != null) {
            lifecycleScope.launch {
                RelayManager.startScreenSession(
                    applicationContext,
                    current,
                    result.resultCode,
                    requireNotNull(result.data),
                    notifId,
                )
                finish()
            }
        } else {
            lifecycleScope.launch {
                val reason = if (RequestCodec.isExpired(current.expiresTs)) {
                    DeclineReason.EXPIRED
                } else {
                    DeclineReason.DECLINED
                }
                RelayManager.declineScreenRequest(applicationContext, current, reason, notifId)
                finish()
            }
        }
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        val current = requestFrom(intent)
        if (current == null) {
            finish()
            return
        }
        request = current
        notifId = intent.getIntExtra(EXTRA_NOTIF_ID, 0)
        if (!RelayManager.beginScreenConsent(applicationContext, current)) {
            finish()
            return
        }
        val manager = getSystemService(MediaProjectionManager::class.java)
        consentLauncher.launch(manager.createScreenCaptureIntent())
    }

    companion object {
        private const val EXTRA_REQUEST_ID = "screen_request_id"
        private const val EXTRA_REQUESTER_ID = "screen_requester_id"
        private const val EXTRA_ORIGIN_ID = "screen_origin_id"
        private const val EXTRA_REQUESTER_NAME = "screen_requester_name"
        private const val EXTRA_TARGET_ID = "screen_target_id"
        private const val EXTRA_EXPIRES_TS = "screen_expires_ts"
        private const val EXTRA_GRANT = "screen_grant"
        private const val EXTRA_TS = "screen_ts"
        private const val EXTRA_NOTIF_ID = "screen_notif_id"

        /** Intent used to open the system consent from a request entry point. */
        internal fun intent(context: Context, request: RequestEnvelope, notifId: Int): Intent =
            Intent(context, ScreenConsentActivity::class.java)
                .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
                .putExtra(EXTRA_NOTIF_ID, notifId)
                .putExtra(EXTRA_REQUEST_ID, request.requestId)
                .putExtra(EXTRA_REQUESTER_ID, request.requesterId)
                .putExtra(EXTRA_ORIGIN_ID, request.originId)
                .putExtra(EXTRA_REQUESTER_NAME, request.requesterName)
                .putExtra(EXTRA_TARGET_ID, request.targetId)
                .putExtra(EXTRA_EXPIRES_TS, request.expiresTs)
                .putExtra(EXTRA_GRANT, request.grant)
                .putExtra(EXTRA_TS, request.ts)

        private fun requestFrom(intent: Intent): RequestEnvelope? {
            val requestId = intent.getStringExtra(EXTRA_REQUEST_ID) ?: return null
            val requesterId = intent.getStringExtra(EXTRA_REQUESTER_ID) ?: return null
            val requesterName = intent.getStringExtra(EXTRA_REQUESTER_NAME) ?: return null
            val targetId = intent.getStringExtra(EXTRA_TARGET_ID) ?: return null
            val grant = intent.getStringExtra(EXTRA_GRANT) ?: return null
            return RequestEnvelope(
                requestId = requestId,
                requesterId = requesterId,
                originId = intent.getStringExtra(EXTRA_ORIGIN_ID),
                requesterName = requesterName,
                targetId = targetId,
                kind = RequestKind.SCREEN,
                expiresTs = intent.getLongExtra(EXTRA_EXPIRES_TS, 0L),
                grant = grant,
                ts = intent.getLongExtra(EXTRA_TS, 0L),
            )
        }
    }
}

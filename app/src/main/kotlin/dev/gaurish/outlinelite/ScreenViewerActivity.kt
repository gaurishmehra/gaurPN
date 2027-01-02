package dev.gaurish.outlinelite

import android.content.Context
import android.content.Intent
import android.graphics.Color
import android.graphics.SurfaceTexture
import android.media.MediaCodec
import android.media.MediaFormat
import android.os.Bundle
import android.os.SystemClock
import android.view.Gravity
import android.view.Surface
import android.view.TextureView
import android.view.WindowManager
import android.widget.Button
import android.widget.FrameLayout
import android.widget.LinearLayout
import android.widget.TextView
import androidx.activity.ComponentActivity
import androidx.core.view.ViewCompat
import androidx.core.view.WindowInsetsCompat
import androidx.lifecycle.lifecycleScope
import dev.gaurish.outlinelite.data.KeyRepository
import dev.gaurish.outlinelite.transfer.Crypto
import dev.gaurish.outlinelite.transfer.LiveConnection
import dev.gaurish.outlinelite.transfer.RelayConnection
import dev.gaurish.outlinelite.transfer.RelayEndpoint
import dev.gaurish.outlinelite.transfer.RelayManager
import dev.gaurish.outlinelite.transfer.ResumeTarget
import dev.gaurish.outlinelite.transfer.ScreenFrameReader
import dev.gaurish.outlinelite.transfer.ScreenFreshRequestGate
import dev.gaurish.outlinelite.transfer.ScreenPlaybackClock
import dev.gaurish.outlinelite.transfer.ScreenShareRequest
import dev.gaurish.outlinelite.transfer.ScreenStream
import dev.gaurish.outlinelite.transfer.ScreenViewerAction
import dev.gaurish.outlinelite.transfer.ScreenViewerEvent
import dev.gaurish.outlinelite.transfer.ScreenViewerPhase
import dev.gaurish.outlinelite.transfer.ScreenViewerResumePolicy
import dev.gaurish.outlinelite.transfer.ScreenViewerState
import dev.gaurish.outlinelite.transfer.freshRequestPeer
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch
import okhttp3.Call
import okhttp3.Request
import java.io.IOException
import java.io.InputStream
import java.nio.ByteBuffer
import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicLong

/** Displays one desktop-to-phone HEVC screen-share session. */
class ScreenViewerActivity : ComponentActivity() {

    private val destroyed = AtomicBoolean(false)
    private val remoteEnded = AtomicBoolean(false)
    private val streamStarted = AtomicBoolean(false)
    private val decoderLock = Any()
    private val receiverGeneration = AtomicLong(0L)
    private val surfaceGeneration = AtomicLong(0L)
    private val playbackClock = ScreenPlaybackClock()

    /** Guarded by decoderLock; identifies the receiver that owns the codec. */
    @Volatile private var decoderOwner = 0L
    @Volatile private var surfaceAvailable = false

    /**
     * Guards the resume policy state. Every event goes through
     * [dispatchEvent], which reduces under this lock and executes the
     * returned actions outside it.
     */
    private val policyLock = Any()
    private val dispatchLock = Any()
    private var policyState = ScreenViewerState()

    @Volatile private var call: Call? = null
    @Volatile private var receiverJob: Job? = null
    @Volatile private var decoder: MediaCodec? = null
    @Volatile private var decoderSurface: Surface? = null

    /** Single-shot resume retry timer; cancelled on user stop or onDestroy. */
    private var retryJob: Job? = null

    /** In-flight fresh requestPeerScreen call; cancelled on user stop. */
    private var freshRequestJob: Job? = null

    /** Rejects results and timers from superseded fresh-request generations. */
    private val freshGate = ScreenFreshRequestGate()

    private lateinit var surfaceView: TextureView
    private lateinit var statusView: TextView
    private var fittedWidth = 0
    private var fittedHeight = 0

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        val current = requestFrom(intent)
        if (current == null) {
            finish()
            return
        }
        synchronized(policyLock) {
            policyState = ScreenViewerState(
                request = current,
                resumeTarget = ResumeTarget(current.targetId, current.targetName),
            )
        }
        window.addFlags(WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON)
        // Remote desktop content must not be recaptured by an outgoing phone
        // screen share. Secure windows stay visible locally but are excluded
        // from MediaProjection, preventing a mirrored capture loop.
        window.addFlags(WindowManager.LayoutParams.FLAG_SECURE)
        buildView(current.targetName)

        surfaceView.surfaceTextureListener = object : TextureView.SurfaceTextureListener {
            override fun onSurfaceTextureAvailable(st: SurfaceTexture, width: Int, height: Int) {
                surfaceGeneration.incrementAndGet()
                surfaceAvailable = true
                dispatchEvent(ScreenViewerEvent.SurfaceAvailable)
            }

            override fun onSurfaceTextureSizeChanged(st: SurfaceTexture, width: Int, height: Int) = Unit

            override fun onSurfaceTextureDestroyed(st: SurfaceTexture): Boolean {
                surfaceAvailable = false
                surfaceGeneration.incrementAndGet()
                // A covered surface (MediaProjection consent, permission
                // dialog) must not finish the viewer. The policy decides
                // whether to retry the pending request or issue a fresh one.
                dispatchEvent(ScreenViewerEvent.SurfaceDestroyed)
                // Return true: per the Android docs for
                // TextureView.SurfaceTextureListener.onSurfaceTextureDestroyed,
                // returning true means the framework releases the
                // SurfaceTexture after this callback returns. We deliberately
                // do NOT call st.release() ourselves — a manual release here
                // could race a blocking dequeueInputBuffer inside the
                // receiver coroutine. The policy has already synchronously
                // cancelled the receiver and released the decoder
                // (codec.stop + codec.release + Surface.release) within
                // dispatchEvent, so the codec no longer references this
                // SurfaceTexture by the time the framework releases it.
                // Remaining race: the receiver coroutine may still be
                // unwinding from the cancelled call, but any further
                // MediaCodec operation throws IllegalStateException (caught
                // in receiveLoop) rather than touching the SurfaceTexture.
                return true
            }

            override fun onSurfaceTextureUpdated(st: SurfaceTexture) = Unit
        }

        lifecycleScope.launch {
            RelayManager.screenDeclines.collect { decline ->
                // Read the current request id under the lock: after a
                // mid-stream resume the fresh request replaces the original,
                // and a decline for the stale id must not finish the viewer.
                val currentRequest = synchronized(policyLock) { policyState.request }
                if (currentRequest != null && decline.requestId == currentRequest.requestId) {
                    showStatus("Request ${decline.reason.wire}")
                    dispatchEvent(ScreenViewerEvent.Declined(decline.reason, decline.requestId))
                }
            }
        }
        lifecycleScope.launch {
            RelayConnection.linkState.collect { alive ->
                if (!alive && !destroyed.get() && !remoteEnded.get()) {
                    showStatus("Relay link lost; waiting for the stream to stop")
                    call?.cancel()
                }
            }
        }
    }

    // ---------------------------------------------------- policy dispatch

    /**
     * Serializes reduction and its actions so an older surface event cannot
     * release a decoder started by a newer event. Fresh results recheck their
     * generation after acquiring the same lock used to invalidate them.
     */
    private fun dispatchEvent(event: ScreenViewerEvent, freshGeneration: Long? = null) {
        synchronized(dispatchLock) {
            if (destroyed.get() && event != ScreenViewerEvent.UserStop) return
            if (freshGeneration != null && !freshGate.isCurrent(freshGeneration)) return
            val actions = synchronized(policyLock) {
                val (next, acts) = ScreenViewerResumePolicy.reduce(policyState, event)
                policyState = next
                acts
            }
            for (action in actions) executeAction(action)
        }
    }

    private fun executeAction(action: ScreenViewerAction) {
        when (action) {
            is ScreenViewerAction.StartReceiver -> startReceiver(action.request)
            ScreenViewerAction.CancelReceiver -> {
                receiverJob?.cancel()
                receiverJob = null
                call?.cancel()
                call = null
            }
            ScreenViewerAction.ReleaseDecoder -> releaseDecoder()
            is ScreenViewerAction.CancelPeerRequest -> cancelPeerRequest(action.request)
            ScreenViewerAction.IssueFreshRequest -> issueFreshRequest()
            is ScreenViewerAction.ScheduleRetry -> scheduleRetry(action.delayMs)
            ScreenViewerAction.Finish -> finishOnMain()
        }
    }

    // ------------------------------------------------------ fresh request

    /**
     * Issues a fresh requestPeerScreen after a mid-stream surface loss.
     * Reconstructs the ClusterPeer via [freshRequestPeer], which reads the
     * target from [ScreenViewerState.resumeTarget] — preserved across the
     * request=null transition on mid-stream loss. The result is fed back as
     * FreshRequestReady or FreshRequestFailed; the policy bounds retries.
     */
    private fun issueFreshRequest() {
        val peer = synchronized(policyLock) { policyState.freshRequestPeer() } ?: return
        if (destroyed.get()) return
        val generation = freshGate.next()
        freshRequestJob?.cancel()
        freshRequestJob = lifecycleScope.launch(Dispatchers.IO) {
            val fresh = try {
                RelayManager.requestPeerScreen(applicationContext, peer)
            } catch (c: CancellationException) {
                throw c
            } catch (_: Throwable) {
                null
            }
            if (destroyed.get() || !freshGate.isCurrent(generation)) return@launch
            if (fresh != null) {
                dispatchEvent(ScreenViewerEvent.FreshRequestReady(fresh), generation)
            } else {
                dispatchEvent(ScreenViewerEvent.FreshRequestFailed, generation)
            }
        }
    }

    /**
     * Schedules a single-shot resume retry. This timer exists only after a
     * real fresh-request failure and never repeats on its own — each retry
     * is a new single-shot schedule driven by the policy's bounded count.
     */
    private fun scheduleRetry(delayMs: Long) {
        val generation = freshGate.next()
        retryJob?.cancel()
        retryJob = lifecycleScope.launch {
            delay(delayMs)
            if (destroyed.get() || !freshGate.isCurrent(generation)) return@launch
            dispatchEvent(ScreenViewerEvent.RetryTimerFired, generation)
        }
    }

    /**
     * Cancels a peer request. When the remote already ended the stream, only
     * local state is dropped; otherwise a stop is sent to the desktop.
     */
    private fun cancelPeerRequest(request: ScreenShareRequest) {
        if (remoteEnded.get()) {
            RelayManager.clearPeerScreen(request.requestId)
        } else {
            RelayManager.cancelPeerScreen(applicationContext, request)
        }
    }

    // ------------------------------------------------------------ receiver

    private fun startReceiver(current: ScreenShareRequest) {
        if (destroyed.get() || receiverJob?.isActive == true) return
        // Reset only after the guard, and only when a receiver actually
        // starts. A duplicate StartReceiver during a healthy stream is
        // rejected above and must not clear the flag — a later failure
        // would then incorrectly take the pre-stream retry path instead of
        // terminating. After a mid-stream resume the old session set this
        // true; the fresh receiver must start with it false so its
        // pre-stream failures are retryable.
        streamStarted.set(false)
        val owner = receiverGeneration.incrementAndGet()
        receiverJob = lifecycleScope.launch(Dispatchers.IO) {
            receiveLoop(current, owner)
        }
    }

    private fun isCurrentReceiver(owner: Long): Boolean =
        !destroyed.get() && receiverGeneration.get() == owner

    private fun canDispatchReceiverEvent(owner: Long, request: ScreenShareRequest): Boolean {
        if (!isCurrentReceiver(owner)) return false
        return synchronized(policyLock) {
            policyState.phase != ScreenViewerPhase.TERMINAL &&
                policyState.request?.requestId == request.requestId
        }
    }

    private suspend fun receiveLoop(current: ScreenShareRequest, owner: Long) {
        try {
            val token = KeyRepository.getClusterToken(applicationContext)
            if (token.isBlank()) throw IOException("cluster token is missing")
            val (relayToken, peerCryptoKey) = Crypto.deriveSubKeys(token)
            val expectedSession = ScreenStream.sessionId(peerCryptoKey, current.requestId)
            if (expectedSession != current.sessionId) {
                throw IOException("screen session does not match its request")
            }
            val frameKey = ScreenStream.screenKey(peerCryptoKey, current.sessionId)
            val host = RelayEndpoint.host(applicationContext)
            val url = ScreenStream.receiverPipeUrl(host, current.sessionId)

            while (isCurrentReceiver(owner) && System.currentTimeMillis() < current.expiresTs) {
                if (!RelayConnection.isConnected) {
                    delay(250)
                    continue
                }
                val request = Request.Builder()
                    .url(url)
                    .header("X-Gaur-Token", relayToken)
                    .get()
                    .build()
                val newCall = LiveConnection.client.newCall(request)
                call = newCall
                var attemptFailure: Throwable? = null
                var retryable = true
                try {
                    newCall.execute().use { response ->
                        when (response.code) {
                            200 -> {
                                if (!canDispatchReceiverEvent(owner, current)) return
                                streamStarted.set(true)
                                dispatchEvent(ScreenViewerEvent.StreamStarted)
                                showStatus("Live · ${current.targetName}")
                                val body = response.body ?: throw IOException("relay returned an empty stream")
                                decodeStream(body.byteStream(), frameKey, current, owner)
                                // Clean EOF: the desktop stopped sharing.
                                // The policy's StreamEnded action clears the
                                // peer request via cancelPeerRequest().
                                if (!canDispatchReceiverEvent(owner, current)) return
                                remoteEnded.set(true)
                                showStatus("Stream ended")
                                dispatchEvent(ScreenViewerEvent.StreamEnded)
                                return
                            }
                            504 -> showStatus("Waiting for ${current.targetName} to accept…")
                            else -> {
                                retryable = false
                                throw IOException("relay returned HTTP ${response.code}")
                            }
                        }
                    }
                } catch (c: CancellationException) {
                    throw c
                } catch (t: Throwable) {
                    attemptFailure = t
                } finally {
                    if (call === newCall) call = null
                }

                val failure = attemptFailure
                if (failure != null) {
                    if (!isCurrentReceiver(owner)) return
                    if (streamStarted.get() || !retryable) {
                        if (canDispatchReceiverEvent(owner, current)) {
                            dispatchEvent(ScreenViewerEvent.StreamFailed)
                        }
                        return
                    }
                    if (System.currentTimeMillis() >= current.expiresTs) {
                        if (canDispatchReceiverEvent(owner, current)) {
                            dispatchEvent(ScreenViewerEvent.StreamFailed)
                        }
                        return
                    }
                    // Only pre-stream dial/rendezvous failures are retried.
                    // Never splice a new encoded stream into a live decoder.
                    showStatus("Waiting for ${current.targetName} to accept…")
                }
                if (!destroyed.get() && System.currentTimeMillis() < current.expiresTs) {
                    delay(1_000)
                }
            }
            if (canDispatchReceiverEvent(owner, current)) {
                dispatchEvent(ScreenViewerEvent.StreamFailed)
            }
        } catch (c: CancellationException) {
            throw c
        } catch (t: Throwable) {
            if (canDispatchReceiverEvent(owner, current)) {
                dispatchEvent(ScreenViewerEvent.StreamFailed)
            }
        } finally {
            releaseDecoder(owner)
        }
    }

    private fun surfaceUsable(owner: Long, surfaceId: Long, request: ScreenShareRequest): Boolean =
        surfaceAvailable && surfaceGeneration.get() == surfaceId &&
            canDispatchReceiverEvent(owner, request)

    /** Every codec call and release is serialized by decoderLock. */
    private fun decoderOperational(
        codec: MediaCodec,
        owner: Long,
        surfaceId: Long,
        request: ScreenShareRequest,
    ): Boolean = decoder === codec && decoderOwner == owner &&
        surfaceUsable(owner, surfaceId, request)

    /** Decodes CSD frame zero followed by sequential Annex-B access units. */
    private suspend fun decodeStream(
        input: InputStream,
        frameKey: ByteArray,
        current: ScreenShareRequest,
        owner: Long,
    ) {
        val reader = ScreenFrameReader(input, frameKey, current.sessionId)
        val csd = reader.next() ?: throw IOException("screen stream had no codec configuration")
        val format = MediaFormat.createVideoFormat("video/hevc", 1280, 720).apply {
            setByteBuffer("csd-0", ByteBuffer.wrap(csd))
            setInteger(MediaFormat.KEY_FRAME_RATE, 5)
        }
        val surfaceId = surfaceGeneration.get()
        val codec = MediaCodec.createDecoderByType("video/hevc")
        try {
            synchronized(decoderLock) {
                if (!surfaceUsable(owner, surfaceId, current)) {
                    throw CancellationException("viewer surface or receiver changed")
                }
                val texture = surfaceView.surfaceTexture
                    ?: throw IOException("viewer surface is not ready")
                val surface = Surface(texture)
                try {
                    codec.configure(format, surface, null, 0)
                    codec.start()
                    decoder = codec
                    decoderSurface = surface
                    decoderOwner = owner
                } catch (t: Throwable) {
                    runCatching { codec.release() }
                    runCatching { surface.release() }
                    throw t
                }
            }
        } catch (t: Throwable) {
            runCatching { codec.release() }
            throw t
        }
        playbackClock.reset()

        var frameIndex = 1L
        while (decoderOperational(codec, owner, surfaceId, current)) {
            drainDecoder(codec, owner, surfaceId, current)
            val frame = reader.next() ?: break
            queueAccessUnit(codec, frame, frameIndex, owner, surfaceId, current)
            frameIndex++
        }
    }

    /** Queues every byte; a large access unit may span several input buffers. */
    private suspend fun queueAccessUnit(
        codec: MediaCodec,
        frame: ByteArray,
        frameIndex: Long,
        owner: Long,
        surfaceId: Long,
        current: ScreenShareRequest,
    ) {
        var offset = 0
        val presentationTimeUs = frameIndex * 200_000L
        while (offset < frame.size && decoderOperational(codec, owner, surfaceId, current)) {
            drainDecoder(codec, owner, surfaceId, current)
            val inputIndex = synchronized(decoderLock) {
                if (!decoderOperational(codec, owner, surfaceId, current)) {
                    null
                } else {
                    codec.dequeueInputBuffer(10_000)
                }
            } ?: return
            if (inputIndex < 0) continue
            var count = 0
            val queued = synchronized(decoderLock) {
                if (!decoderOperational(codec, owner, surfaceId, current)) {
                    false
                } else {
                    val buffer = codec.getInputBuffer(inputIndex)
                        ?: throw IOException("decoder lost an input buffer")
                    buffer.clear()
                    count = minOf(buffer.remaining(), frame.size - offset)
                    if (count <= 0) throw IOException("decoder input buffer is too small")
                    buffer.put(frame, offset, count)
                    codec.queueInputBuffer(inputIndex, 0, count, presentationTimeUs, 0)
                    true
                }
            }
            if (!queued) return
            offset += count
        }
    }

    private suspend fun drainDecoder(
        codec: MediaCodec,
        owner: Long,
        surfaceId: Long,
        current: ScreenShareRequest,
    ) {
        val info = MediaCodec.BufferInfo()
        while (decoderOperational(codec, owner, surfaceId, current)) {
            val outputIndex = synchronized(decoderLock) {
                if (!decoderOperational(codec, owner, surfaceId, current)) {
                    null
                } else {
                    codec.dequeueOutputBuffer(info, 0)
                }
            } ?: return
            when (outputIndex) {
                MediaCodec.INFO_TRY_AGAIN_LATER -> return
                MediaCodec.INFO_OUTPUT_FORMAT_CHANGED -> Unit
                else -> if (outputIndex >= 0) {
                    val decision = playbackClock.decide(
                        info.presentationTimeUs,
                        SystemClock.uptimeMillis() * 1_000L,
                    )
                    if (decision.delayUs > 0L) delay(decision.delayUs / 1_000L)
                    val released = synchronized(decoderLock) {
                        if (!decoderOperational(codec, owner, surfaceId, current)) {
                            false
                        } else {
                            try {
                                codec.releaseOutputBuffer(
                                    outputIndex,
                                    info.size > 0 && decision.render,
                                )
                                true
                            } catch (t: IllegalStateException) {
                                if (!decoderOperational(codec, owner, surfaceId, current)) {
                                    false
                                } else {
                                    throw t
                                }
                            }
                        }
                    }
                    if (!released) return
                    if (info.flags and MediaCodec.BUFFER_FLAG_END_OF_STREAM != 0) return
                }
            }
        }
    }

    private fun releaseDecoder(expectedOwner: Long? = null) {
        synchronized(decoderLock) {
            if (expectedOwner == null || decoderOwner == expectedOwner) {
                val current = decoder
                val surface = decoderSurface
                decoder = null
                decoderSurface = null
                decoderOwner = 0L
                if (current != null) {
                    runCatching { current.stop() }
                    runCatching { current.release() }
                }
                runCatching { surface?.release() }
            }
        }
    }

    // ---------------------------------------------------------------- view

    private fun buildView(peerName: String) {
        val root = FrameLayout(this).apply { setBackgroundColor(Color.BLACK) }
        surfaceView = TextureView(this)
        root.addView(
            surfaceView,
            FrameLayout.LayoutParams(
                FrameLayout.LayoutParams.MATCH_PARENT,
                FrameLayout.LayoutParams.MATCH_PARENT,
                Gravity.CENTER,
            ),
        )

        val overlay = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            setBackgroundColor(0xB0000000.toInt())
            setPadding(16, 8, 16, 8)
        }
        val bar = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
        }
        statusView = TextView(this).apply {
            text = "Waiting for $peerName to allow screen sharing…"
            setTextColor(Color.WHITE)
            textSize = 16f
            maxLines = 2
            layoutParams = LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f)
        }
        bar.addView(statusView)
        bar.addView(Button(this).apply {
            text = "Stop"
            layoutParams = LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.WRAP_CONTENT,
                LinearLayout.LayoutParams.WRAP_CONTENT,
            )
            setOnClickListener { dispatchEvent(ScreenViewerEvent.UserStop) }
        })
        overlay.addView(bar)
        root.addView(
            overlay,
            FrameLayout.LayoutParams(
                FrameLayout.LayoutParams.MATCH_PARENT,
                FrameLayout.LayoutParams.WRAP_CONTENT,
                Gravity.TOP,
            ),
        )
        root.addOnLayoutChangeListener { _, left, top, right, bottom, _, _, _, _ ->
            fitSurface(right - left, bottom - top)
        }
        ViewCompat.setOnApplyWindowInsetsListener(root) { _, insets ->
            val bars = insets.getInsets(WindowInsetsCompat.Type.systemBars())
            overlay.setPadding(bars.left + 16, bars.top + 8, bars.right + 16, bars.bottom + 8)
            insets
        }
        setContentView(root)
        ViewCompat.requestApplyInsets(root)
        root.post { fitSurface(root.width, root.height) }
    }

    /** Keeps the 1280x720 encoder image centered without stretching it. */
    private fun fitSurface(width: Int, height: Int) {
        if (width <= 0 || height <= 0 || !::surfaceView.isInitialized) return
        val fittedW: Int
        val fittedH: Int
        if (width * 9 > height * 16) {
            fittedH = height
            fittedW = height * 16 / 9
        } else {
            fittedW = width
            fittedH = width * 9 / 16
        }
        if (fittedW == fittedWidth && fittedH == fittedHeight) return
        fittedWidth = fittedW
        fittedHeight = fittedH
        surfaceView.layoutParams = FrameLayout.LayoutParams(fittedW, fittedH, Gravity.CENTER)
    }

    // -------------------------------------------------------------- status

    private fun showStatus(message: String) {
        runOnUiThread {
            if (!destroyed.get() && ::statusView.isInitialized) statusView.text = message
        }
    }

    private fun finishOnMain() {
        runOnUiThread { if (!destroyed.get()) finish() }
    }

    // ------------------------------------------------------------ lifecycle

    override fun onDestroy() {
        if (destroyed.compareAndSet(false, true)) {
            synchronized(dispatchLock) { freshGate.invalidate() }
            // Cancel resume work first: a pending retry timer or in-flight
            // fresh request must not fire after the activity is gone.
            retryJob?.cancel()
            retryJob = null
            freshRequestJob?.cancel()
            freshRequestJob = null
            // Drive the policy to terminal. This emits CancelReceiver,
            // ReleaseDecoder, CancelPeerRequest, and Finish — the full
            // cleanup. If the policy is already terminal (the Stop button
            // was tapped), this is a no-op and the cleanup already ran.
            dispatchEvent(ScreenViewerEvent.UserStop)
        }
        window.clearFlags(WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON)
        window.clearFlags(WindowManager.LayoutParams.FLAG_SECURE)
        super.onDestroy()
    }

    companion object {
        private const val EXTRA_REQUEST_ID = "viewer_screen_request_id"
        private const val EXTRA_SESSION_ID = "viewer_screen_session_id"
        private const val EXTRA_TARGET_ID = "viewer_screen_target_id"
        private const val EXTRA_TARGET_NAME = "viewer_screen_target_name"
        private const val EXTRA_EXPIRES_TS = "viewer_screen_expires_ts"

        internal fun intent(context: Context, request: ScreenShareRequest): Intent =
            Intent(context, ScreenViewerActivity::class.java)
                .putExtra(EXTRA_REQUEST_ID, request.requestId)
                .putExtra(EXTRA_SESSION_ID, request.sessionId)
                .putExtra(EXTRA_TARGET_ID, request.targetId)
                .putExtra(EXTRA_TARGET_NAME, request.targetName)
                .putExtra(EXTRA_EXPIRES_TS, request.expiresTs)

        private fun requestFrom(intent: Intent): ScreenShareRequest? {
            val requestId = intent.getStringExtra(EXTRA_REQUEST_ID) ?: return null
            val sessionId = intent.getStringExtra(EXTRA_SESSION_ID) ?: return null
            val targetId = intent.getStringExtra(EXTRA_TARGET_ID) ?: return null
            if (!ScreenStream.isSessionId(sessionId)) return null
            val targetName = intent.getStringExtra(EXTRA_TARGET_NAME)?.ifBlank { targetId } ?: targetId
            val expiresTs = intent.getLongExtra(EXTRA_EXPIRES_TS, 0L)
            if (expiresTs <= 0L) return null
            return ScreenShareRequest(requestId, sessionId, targetId, targetName, expiresTs)
        }
    }
}

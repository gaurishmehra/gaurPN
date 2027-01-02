package dev.gaurish.outlinelite.transfer

import android.app.Activity
import android.app.Service
import android.content.Context
import android.content.Intent
import android.content.pm.ServiceInfo
import android.hardware.camera2.CaptureRequest
import android.hardware.display.DisplayManager
import android.media.MediaCodec
import android.media.MediaCodecInfo
import android.media.MediaFormat
import android.media.projection.MediaProjection
import android.media.projection.MediaProjectionManager
import android.os.Build
import android.os.Bundle
import android.os.SystemClock
import android.os.Handler
import android.os.HandlerThread
import android.os.IBinder
import android.os.Looper
import android.util.Log
import android.util.Range
import android.util.DisplayMetrics
import android.util.Size
import android.view.Display
import android.hardware.display.VirtualDisplay
import android.view.Surface
import androidx.camera.camera2.interop.Camera2Interop
import androidx.camera.camera2.interop.ExperimentalCamera2Interop
import androidx.camera.core.Camera
import androidx.camera.core.CameraSelector
import androidx.camera.core.Preview
import androidx.camera.core.resolutionselector.ResolutionSelector
import androidx.camera.core.resolutionselector.ResolutionStrategy
import androidx.camera.lifecycle.ProcessCameraProvider
import androidx.camera.view.PreviewView
import androidx.core.content.ContextCompat
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.LifecycleOwner
import androidx.lifecycle.LifecycleRegistry
import dev.gaurish.outlinelite.data.KeyRepository
import dev.gaurish.outlinelite.data.TransferSettingsRepository
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.launch
import kotlinx.coroutines.runBlocking
import okhttp3.Call
import okhttp3.MediaType
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.Request
import okhttp3.RequestBody
import okio.BufferedSink
import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicInteger
import java.util.concurrent.atomic.AtomicLong
import java.util.concurrent.atomic.AtomicReference

/**
 * The phone side of a camera stream: CameraX feeds sensor-native frames into
 * a GL pipeline ([CameraGLPipeline]) that rotates them upright and draws them
 * onto a MediaCodec HEVC input surface, and the encrypted Annex-B frames are
 * POSTed to the relay's existing `/pipe` endpoint (role=sender) for the
 * desktop to pull. The relay never sees plaintext: each frame is sealed with
 * K_cam and an index-bound AAD ([CameraStream]), and only ciphertext crosses
 * the wire. The rotation comes from the bound camera's sensor orientation
 * and the display rotation, computed once at bind; the tier, fps, and
 * rotation controls live here too, and the desktop's `cam_control` routes
 * through the same apply functions the in-app screen uses.
 *
 * Teardown is event-driven: the Stop action, a `cam_control` stop, link-state
 * loss, or the pipe socket closing (desktop hang-up, relay 504/409, tunnel
 * drop) all land in one place. I/O deadlines are backstops, not session timers.
 *
 * The request slot is held from accept until teardown, so a second camera
 * request or a fetch is answered busy while this session lives.
 */
class CameraStreamService : Service() {

    private val mainHandler = Handler(Looper.getMainLooper())
    private val serviceScope = CoroutineScope(SupervisorJob() + Dispatchers.IO)

    /** Single-shot teardown guard; every end of the pipe funnels through it. */
    private val stopping = AtomicBoolean(false)
    private val tornDown = AtomicBoolean(false)

    /** Set only by the local Stop intent, never by transport or codec failure. */
    @Volatile
    private var peerStopRequested = false

    /**
     * True once the encoder, the camera, and the writer pipe are all up. A
     * control that beats the startup window is dropped rather than racing
     * [bindAndEncode] into a second encoder.
     */
    @Volatile
    private var sessionReady = false

    /**
     * Pacing between the encoder and the socket. Predictive frames are dropped
     * only while waiting for a sync frame, which always displaces stale frames.
     * The AAD index is assigned only when a frame is actually written.
     */
    private val framePacer = CameraFramePacer(FRAME_QUEUE_CAPACITY, CameraGeometry.SYNC_REQUEST_FRAME_GAP)

    /** Codec configuration is sent before the next access unit, never dropped. */
    private val pendingCsd = AtomicReference<ByteArray?>(null)

    /** Output buffers in this encoder generation; the first is always sync. */
    private val encoderOutputFrames = AtomicLong(0L)

    /** Count of frames sent so far; the AAD frame index, starting at the csd. */
    private val sentFrames = AtomicLong(0L)

    @Volatile
    private var requestId: String? = null

    @Volatile
    private var sessionId: String? = null

    @Volatile
    private var encoderGeneration = 0

    @Volatile
    private var encoderSurface: Surface? = null

    /** Session constants captured at start; reused for rebinds and tier changes. */
    @Volatile
    private var relayHost: String? = null

    @Volatile
    private var relayToken: String? = null

    @Volatile
    private var camKey: ByteArray? = null

    private var requesterId: String = ""
    private var requesterName: String = ""

    /** The stable origin id of the viewer; matches the devices-card peer row. */
    private var requesterOriginId: String = ""

    private var tier: CameraTier = CameraTier.BALANCED

    /** Capture rate, 30 or 60; 60 doubles the encoder bitrate. Phone-local. */
    private var fps = CameraGeometry.FPS_30

    private var lens: CameraLens = CameraLens.BACK
    private var torchOn = false
    private var aspect: CameraGeometry.CameraAspect = CameraGeometry.CameraAspect.FILL

    /**
     * Adaptive bitrate. The tunnel and the home uplink are not dedicated: a
     * fixed 8 Mbps pushed into a link that cannot carry it does not degrade
     * the picture, it queues — every buffer along the chain (lwIP, the
     * router, the relay's pipe) fills, and the viewer watches a scene from
     * ten seconds ago. The ladder reacts to the only honest signal,
     * backpressure: a dropped frame means the socket is behind, so the
     * bitrate steps down; a run of clean writes means the path has room, so
     * it steps back up toward the tier's target. Everything rides existing
     * frame flow — no timers.
     */
    private val targetBitrate = AtomicInteger(0)
    private val currentBitrate = AtomicInteger(0)
    private val cleanWrites = AtomicInteger(0)
    private var lastLatencyStepAt = 0L
    private var lastSyncRequestAt = 0L
    @Volatile
    private var latencyFeedbackActive = false
    @Volatile
    private var lastLatencyReportAt = 0L
    private val latencyRecovery = CameraGeometry.LatencyRecovery(CameraGeometry.LATENCY_RECOVERY_MS)

    /**
     * Clockwise rotation baked into the stream by the GL pipeline, computed
     * once from the bound camera and changed only by the user cycling it.
     */
    private var rotationDeg = 0

    private var lifecycleOwner: ServiceLifecycleOwner? = null
    private var cameraProvider: ProcessCameraProvider? = null
    private var camera: Camera? = null
    private var codec: MediaCodec? = null
    private var encoderThread: HandlerThread? = null
    private var writerCall: Call? = null
    private var writerJob: Job? = null
    private var linkWatchJob: Job? = null

    /** The GL rotation stage between the camera and the encoder. */
    private var glPipeline: CameraGLPipeline? = null

    /** The local display Preview use case, while the preview screen is up. */
    private var displayPreview: Preview? = null

    /** True for MediaProjection screen capture instead of a camera source. */
    private var screenShare = false
    private var timestampsEnabled = false
    private var projectionResultCode = 0
    private var projectionData: Intent? = null
    private var mediaProjection: MediaProjection? = null
    private var projectionCallback: MediaProjection.Callback? = null
    private var virtualDisplay: VirtualDisplay? = null
    private var screenWidth = 0
    private var screenHeight = 0
    private var screenDpi = 0

    /** True once this session learned the sensor refuses the pinned fps range. */
    private var aeFallback = false

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onCreate() {
        super.onCreate()
        val owner = ServiceLifecycleOwner()
        lifecycleOwner = owner
        activeService = this
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        when (intent?.action) {
            ACTION_START -> handleStart(intent)
            ACTION_STOP -> stopSession(notifyPeer = true)
            // A stray delivery still ends the session, but is not evidence of
            // an explicit user Stop and therefore sends no peer notice.
            else -> stopSession()
        }
        // A stream must not resurrect itself: after process death the desktop
        // re-dials only until expires_ts, and a redelivered start would emit
        // frame indices the receiver can no longer match.
        return START_NOT_STICKY
    }

    override fun onDestroy() {
        teardown()
        activeService = null
        serviceScope.cancel()
        super.onDestroy()
    }

    // --------------------------------------------------------------- start

    private fun handleStart(intent: Intent) {
        val requestId = intent.getStringExtra(EXTRA_REQUEST_ID)
        val sessionId = intent.getStringExtra(EXTRA_SESSION_ID)
        if (this.requestId != null) {
            // The request slot guarantees one live session; a second start
            // would orphan the first lease, so it is refused outright. The
            // foreground contract of this delivery is met by refreshing the
            // existing notification.
            Log.w(TAG, "Camera session already live; ignoring restart")
            startForegroundCompat()
            return
        }
        // Validate before claiming anything: an invalid delivery must not
        // adopt ids whose lease it can then release by accident. The
        // manager derives the session id itself, so this is defense only.
        if (requestId.isNullOrBlank() || sessionId.isNullOrBlank() || !CameraStream.isSessionId(sessionId)) {
            Log.w(TAG, "Camera start with invalid extras; stopping")
            startForegroundCompat()
            stopSession()
            return
        }
        peerStopRequested = false
        screenShare = intent.getBooleanExtra(EXTRA_SCREEN_SHARE, false)
        timestampsEnabled = intent.getBooleanExtra(EXTRA_CLOCK_SYNC, false)
        projectionResultCode = intent.getIntExtra(EXTRA_PROJECTION_RESULT_CODE, 0)
        projectionData = projectionDataFrom(intent)
        requesterId = intent.getStringExtra(EXTRA_REQUESTER_ID) ?: ""
        requesterName = intent.getStringExtra(EXTRA_REQUESTER_NAME) ?: ""
        requesterOriginId = intent.getStringExtra(EXTRA_REQUESTER_ORIGIN_ID) ?: ""
        // Claim the ids first: when the system denies the foreground start —
        // the Android 14+ while-in-use rule bites the auto-accept path —
        // teardown must still release the manager's HELD_UNTIL_RELEASED lease.
        this.requestId = requestId
        this.sessionId = sessionId
        // The foreground-service contract must be met before any other
        // outcome: a startForegroundService delivery that never reaches
        // startForeground crashes the app.
        if (!startForegroundCompat()) return

        serviceScope.launch {
            try {
                startSession()
            } catch (c: CancellationException) {
                throw c
            } catch (t: Throwable) {
                Log.w(TAG, "Camera session $requestId failed: ${t.javaClass.simpleName}")
                stopSession()
            }
        }
    }

    /**
     * Resolves the session constants (default tier/lens, relay subkeys,
     * K_cam) and hands the camera to [bindAndEncode]. Everything from here
     * runs on the main thread through the provider's listener.
     */
    private suspend fun startSession() {
        val quality = runCatching {
            TransferSettingsRepository.getCameraQuality(this)
        }.getOrDefault(TransferSettingsRepository.CAMERA_QUALITY_DEFAULT)
        tier = CameraTier.fromWire(quality) ?: CameraTier.BALANCED
        val lensWire = runCatching {
            TransferSettingsRepository.getCameraLens(this)
        }.getOrDefault(TransferSettingsRepository.CAMERA_LENS_DEFAULT)
        lens = CameraLens.fromWire(lensWire) ?: CameraLens.BACK

        val token = runCatching { KeyRepository.getClusterToken(this) }.getOrDefault("")
        if (token.isBlank()) {
            stopSession()
            return
        }
        val (relayToken, peerCryptoKey) = Crypto.deriveSubKeys(token)
        val host = runCatching { RelayEndpoint.host(this) }.getOrDefault("")
        if (!RelayHosts.isInTunnelHost(host)) {
            Log.w(TAG, "Refusing relay host for camera session")
            stopSession()
            return
        }
        relayHost = host
        this.relayToken = relayToken
        camKey = if (screenShare) {
            ScreenStream.screenKey(peerCryptoKey, sessionId!!)
        } else {
            CameraStream.cameraKey(peerCryptoKey, sessionId!!)
        }

        if (screenShare) {
            val data = projectionData
            if (projectionResultCode != Activity.RESULT_OK || data == null) {
                stopSession()
                return
            }
            val projection = getSystemService(MediaProjectionManager::class.java)
                ?.getMediaProjection(projectionResultCode, data)
            if (projection == null) {
                stopSession()
                return
            }
            mediaProjection = projection
            bindScreenAndEncode(projection)
            return
        }

        val future = ProcessCameraProvider.getInstance(this)
        future.addListener({
            val provider = runCatching { future.get() }.getOrNull()
            if (provider == null) {
                stopSession()
                return@addListener
            }
            cameraProvider = provider
            try {
                bindAndEncode(provider)
            } catch (t: Throwable) {
                Log.w(TAG, "Camera bind failed: ${t.javaClass.simpleName}")
                stopSession()
            }
        }, ContextCompat.getMainExecutor(this))
    }

    /**
     * Brings up one stream: the GL stage, the camera bound to it, the
     * encoder at the rotation-aware dimensions, and the sender pipe. All on
     * the main thread, as CameraX requires; the encoder drains on its own
     * handler thread and the GL draws on the pipeline's.
     *
     * The camera binds before the encoder so the rotation can be read from
     * the bound camera's sensor orientation — the encoder's dimensions
     * depend on it. Frames that arrive before the encoder attaches are held
     * by the SurfaceTexture and simply not drawn yet.
     */
    private fun bindAndEncode(provider: ProcessCameraProvider) {
        val pipeline = CameraGLPipeline(onError = { stopSession() })
        if (!pipeline.start()) {
            pipeline.release()
            stopSession()
            return
        }
        glPipeline = pipeline
        if (!bindCamera(provider, displayPreview = null)) {
            stopSession()
            return
        }
        rotationDeg = defaultRotation()
        pipeline.setRotation(rotationDeg)
        startEncoderAndAttach()
        startWriterAndPublish()
    }

    /** Starts the encoder and attaches its input surface to the GL stage. */
    private fun startEncoderAndAttach() {
        startEncoder()
        val encoderInput = encoderSurface ?: throw IllegalStateException("encoder has no input surface")
        glPipeline?.attachEncoderSurface(encoderInput)
    }

    /** Starts the writer, link watch, and public session state. */
    private fun startWriterAndPublish() {
        startWriter()
        sessionReady = true
        linkWatchJob = serviceScope.launch {
            RelayConnection.linkState.collect { alive ->
                if (!alive) {
                    Log.i(TAG, "Camera relay link lost; stopping session")
                    stopSession()
                }
            }
        }
        CameraSessionState.streaming(
            requesterName = requesterName.ifBlank { requesterId },
            requesterOriginId = requesterOriginId,
            tier = tier,
            fps = fps,
            lens = lens,
            rotationDeg = rotationDeg,
            screenShare = screenShare,
        )
    }

    /** Feeds a MediaProjection VirtualDisplay through the existing GL pipeline. */
    @Suppress("DEPRECATION")
    private fun bindScreenAndEncode(projection: MediaProjection) {
        val pipeline = CameraGLPipeline(onError = { stopSession() })
        if (!pipeline.start()) {
            pipeline.release()
            stopSession()
            return
        }
        glPipeline = pipeline
        val display = getSystemService(DisplayManager::class.java)
            ?.getDisplay(Display.DEFAULT_DISPLAY)
            ?: throw IllegalStateException("no default display")
        val metrics = DisplayMetrics()
        display.getRealMetrics(metrics)
        screenWidth = metrics.widthPixels
        screenHeight = metrics.heightPixels
        screenDpi = metrics.densityDpi
        rotationDeg = displayRotationDeg()
        pipeline.setRotation(rotationDeg)
        pipeline.setCameraBufferSize(screenWidth, screenHeight)
        aspect = CameraGeometry.CameraAspect.FIT
        pipeline.setAspect(aspect)
        startEncoderAndAttach()

        val callback = object : MediaProjection.Callback() {
            override fun onStop() {
                stopSession()
            }
        }
        projectionCallback = callback
        projection.registerCallback(callback, mainHandler)
        val surface = pipeline.cameraSurface()
            ?: throw IllegalStateException("screen pipeline has no input surface")
        virtualDisplay = projection.createVirtualDisplay(
            "gaur-screen",
            screenWidth,
            screenHeight,
            screenDpi,
            DisplayManager.VIRTUAL_DISPLAY_FLAG_AUTO_MIRROR,
            surface,
            null,
            mainHandler,
        )
        startWriterAndPublish()
    }

    // ------------------------------------------------------------- encoder

    /**
     * Creates and starts the HEVC encoder for the current tier, fps, and
     * rotation: CBR at the tier bitrate (doubled at 60 fps), an i-frame
     * every 1 s, no B-frames (lowest latency), low-latency mode on API 30+,
     * and the tier's exact size and frame rate — swapped at 90/270 so the
     * rotated frame lands in a portrait surface. Frame 0 is the csd the
     * encoder reports through INFO_OUTPUT_FORMAT_CHANGED.
     */
    private fun startEncoder() {
        // The tier target is only the recovery ceiling. A replacement encoder
        // keeps any lower value adaptive control already reached, so a tier or
        // rotation change cannot refill a congested link at the tier maximum.
        val tierBitrate = CameraGeometry.encoderBitrate(tier, fps)
        val bitrate = CameraGeometry.startupBitrate(tierBitrate, currentBitrate.get())
        targetBitrate.set(tierBitrate)
        currentBitrate.set(bitrate)
        cleanWrites.set(0)
        latencyRecovery.reset()
        lastSyncRequestAt = 0L
        framePacer.reset()
        pendingCsd.set(null)
        encoderOutputFrames.set(0)
        val thread = HandlerThread("gaur-camera-encoder").apply { start() }
        encoderThread = thread
        val handler = Handler(thread.looper)
        val encoder = MediaCodec.createEncoderByType(MediaFormat.MIMETYPE_VIDEO_HEVC)
        val size = CameraGeometry.encoderSize(tier, rotationDeg)
        val format = MediaFormat.createVideoFormat(
            MediaFormat.MIMETYPE_VIDEO_HEVC,
            size.width,
            size.height,
        ).apply {
            setInteger(
                MediaFormat.KEY_COLOR_FORMAT,
                MediaCodecInfo.CodecCapabilities.COLOR_FormatSurface,
            )
            setInteger(MediaFormat.KEY_BIT_RATE, bitrate)
            setInteger(MediaFormat.KEY_FRAME_RATE, fps)
            setInteger(MediaFormat.KEY_I_FRAME_INTERVAL, IFRAME_INTERVAL_SECONDS)
            setInteger(
                MediaFormat.KEY_BITRATE_MODE,
                MediaCodecInfo.EncoderCapabilities.BITRATE_MODE_CBR,
            )
            setInteger(MediaFormat.KEY_MAX_B_FRAMES, 0)
            // Realtime priority: the platform may otherwise schedule this
            // encoder as non-realtime and let it queue frames for throughput,
            // which on a live view is indistinguishable from lag.
            setInteger(MediaFormat.KEY_PRIORITY, 0)
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.R) {
                // KEY_LATENCY (API 30): 1 tells the encoder to emit each frame
                // as soon as it is coded instead of holding back a pipeline.
                setInteger(MediaFormat.KEY_LATENCY, 1)
            }
        }
        val generation = encoderGeneration
        encoder.setCallback(object : MediaCodec.Callback() {
            override fun onInputBufferAvailable(codec: MediaCodec, index: Int) = Unit

            override fun onOutputFormatChanged(codec: MediaCodec, format: MediaFormat) {
                if (generation != encoderGeneration) return
                // The Annex-B VPS/SPS/PPS goes out before the next access
                // unit, independently of the predictive-frame drop policy.
                val csd = format.getByteBuffer("csd-0") ?: return
                val bytes = ByteArray(csd.remaining())
                csd.get(bytes)
                if (generation != encoderGeneration) return
                pendingCsd.set(bytes)
            }

            override fun onOutputBufferAvailable(codec: MediaCodec, index: Int, info: MediaCodec.BufferInfo) {
                // A superseded encoder is released mid-tier-change; its last
                // buffers are discarded so indices stay with the new stream.
                if (generation != encoderGeneration) {
                    runCatching { codec.releaseOutputBuffer(index, false) }
                    return
                }
                // The csd already left through the format change; some
                // encoders also emit it as a codec-config buffer.
                if (info.flags and MediaCodec.BUFFER_FLAG_CODEC_CONFIG != 0) {
                    runCatching { codec.releaseOutputBuffer(index, false) }
                    return
                }
                val buffer = runCatching { codec.getOutputBuffer(index) }.getOrNull()
                if (buffer == null) {
                    runCatching { codec.releaseOutputBuffer(index, false) }
                    return
                }
                val bytes = ByteArray(buffer.remaining())
                buffer.get(bytes)
                runCatching { codec.releaseOutputBuffer(index, false) }
                val first = encoderOutputFrames.incrementAndGet() == 1L
                val sync = first || info.flags and SYNC_FRAME_FLAG != 0
                val outgoing = if (screenShare || !timestampsEnabled) {
                    bytes
                } else {
                    runCatching {
                        val sample = LiveTimestamp.sample(
                            presentationUs = info.presentationTimeUs,
                            captureClockUs = SystemClock.uptimeMillis() * 1_000L,
                            encodeClockUs = SystemClock.elapsedRealtimeNanos() / 1_000L,
                            unixMs = System.currentTimeMillis(),
                        )
                        LiveTimestamp.attach(bytes, sample)
                    }.getOrElse { error ->
                        Log.w(TAG, "Camera timestamp attach failed: ${error.javaClass.simpleName}")
                        bytes
                    }
                }
                enqueueFrame(outgoing, sync, generation)
            }

            override fun onError(codec: MediaCodec, e: MediaCodec.CodecException) {
                Log.w(TAG, "Camera encoder error: ${e.javaClass.simpleName}")
                if (generation == encoderGeneration) stopSession()
            }
        }, handler)
        encoder.configure(format, null, null, MediaCodec.CONFIGURE_FLAG_ENCODE)
        val surface = encoder.createInputSurface()
        encoder.start()
        codec = encoder
        encoderSurface = surface
    }

    /** Offers one access unit to the sync-aware pacer and acts on congestion. */
    private fun enqueueFrame(frame: ByteArray, syncFrame: Boolean, generation: Int) {
        if (generation != encoderGeneration) return
        when (framePacer.offer(frame, syncFrame)) {
            CameraFrameOffer.CONGESTED -> {
                adaptiveStepDown()
                requestSyncFrame()
            }
            CameraFrameOffer.SYNC_REQUEST -> requestSyncFrame()
            else -> Unit
        }
    }

    /** Requests a fresh reference frame without restarting the encoder. */
    private fun requestSyncFrame() {
        runCatching {
            codec?.setParameters(
                Bundle().apply { putInt(MediaCodec.PARAMETER_KEY_REQUEST_SYNC_FRAME, 0) },
            )
        }
    }

    // ------------------------------------------------ adaptive bitrate

    /** Steps down once per congestion episode using the tier-relative ladder. */
    private fun adaptiveStepDown() {
        val now = currentBitrate.get()
        if (now <= 0) return
        val next = CameraGeometry.adaptiveDownBitrate(now, targetBitrate.get())
        if (next >= now) return
        if (!currentBitrate.compareAndSet(now, next)) return
        cleanWrites.set(0)
        applyStreamBitrate(next)
        Log.i(TAG, "Camera stream bitrate $now -> $next (backpressure)")
    }

    /**
     * Steps back up after [CameraGeometry.ADAPTIVE_RECOVERY_FRAMES] clean
     * writes, about one second at 30 fps, capped at the tier's target.
     */
    private fun adaptiveStepUpMaybe() {
        if (latencyFeedbackActive) {
            if (SystemClock.uptimeMillis() - lastLatencyReportAt <= 6_000L) return
            latencyFeedbackActive = false
        }
        if (cleanWrites.incrementAndGet() < CameraGeometry.ADAPTIVE_RECOVERY_FRAMES) return
        cleanWrites.set(0)
        val cap = targetBitrate.get()
        val now = currentBitrate.get()
        if (now <= 0 || now >= cap) return
        val next = CameraGeometry.adaptiveUpBitrate(now, cap)
        if (next <= now) return
        if (!currentBitrate.compareAndSet(now, next)) return
        applyStreamBitrate(next)
        Log.i(TAG, "Camera stream bitrate $now -> $next (recovered)")
    }

    /** Applies a live CBR value without restarting the encoder. */
    private fun applyStreamBitrate(bitrate: Int) {
        val encoder = codec ?: return
        runCatching {
            encoder.setParameters(
                Bundle().apply { putInt(MediaCodec.PARAMETER_KEY_VIDEO_BITRATE, bitrate) },
            )
        }
    }

    /** Applies synchronized delay feedback without restarting the encoder. */
    private fun applyLatency(delayMs: Long, rttMs: Long) {
        if (stopping.get() || !sessionReady) return
        val now = SystemClock.uptimeMillis()
        latencyFeedbackActive = true
        lastLatencyReportAt = now
        val current = currentBitrate.get()
        val target = targetBitrate.get()
        val recoveryAllowed = latencyRecovery.stepUpAllowed(delayMs, now, current, target)
        val syncRequested = CameraGeometry.latencyNeedsSync(delayMs) && now - lastSyncRequestAt >= 1_000L
        if (syncRequested) {
            lastSyncRequestAt = now
            requestSyncFrame()
        }
        if (now - lastLatencyStepAt < 1_500L) return
        val action = CameraGeometry.latencyBitrateAction(delayMs, current, target)
        val next = if (action > current && !recoveryAllowed) current else action
        if (next == current) {
            if (syncRequested) Log.i(TAG, "Camera latency ${delayMs}ms rtt ${rttMs}ms sync requested")
            return
        }
        if (!currentBitrate.compareAndSet(current, next)) return
        latencyRecovery.reset()
        lastLatencyStepAt = now
        applyStreamBitrate(next)
        Log.i(TAG, "Camera latency ${delayMs}ms rtt ${rttMs}ms bitrate $current -> $next")
    }

    // -------------------------------------------------------------- camera

    /**
     * Binds the camera to the encoder-feeding Preview (plus the local
     * display Preview when one is attached). The AE target range is pinned
     * to the session fps through Camera2Interop so the sensor cannot
     * silently run a low frame rate and add latency; a sensor that refuses
     * the pinned range falls back to one unpinned bind, logged once per
     * session. PREVIEW+PREVIEW is not guaranteed on every device, so a bind
     * that fails only with the display preview drops it and keeps the stream
     * alive.
     *
     * Returns false only when no use case group can be bound at all.
     */
    private fun bindCamera(provider: ProcessCameraProvider, displayPreview: Preview?): Boolean {
        if (!aeFallback && tryBind(provider, displayPreview, lockFps = true)) return true
        if (!aeFallback && displayPreview == null) {
            aeFallback = true
            Log.w(TAG, "Camera fps lock refused by this sensor; binding without it")
        }
        if (tryBind(provider, displayPreview, lockFps = false)) return true
        if (displayPreview != null) {
            this.displayPreview = null
            Log.w(TAG, "Local preview use case refused; streaming without it")
            return tryBind(provider, null, lockFps = !aeFallback)
        }
        return false
    }

    private fun tryBind(provider: ProcessCameraProvider, displayPreview: Preview?, lockFps: Boolean): Boolean {
        val owner = lifecycleOwner ?: return false
        // A failed bind may leave half of the group attached; every attempt
        // starts from a clean camera.
        runCatching { provider.unbindAll() }
        val encoderFeed = Preview.Builder()
            .setResolutionSelector(resolutionSelector(tier))
            .apply { if (lockFps) lockCaptureFps(this) }
            .build()
        encoderFeed.setSurfaceProvider(
            ContextCompat.getMainExecutor(this),
            Preview.SurfaceProvider { request ->
                val surface = glPipeline?.cameraSurface()
                if (surface == null) {
                    request.willNotProvideSurface()
                    return@SurfaceProvider
                }
                // The camera writes into the GL pipeline's SurfaceTexture
                // at the requested, sensor-native size; the pipeline rotates
                // into the encoder surface. A rebind (lens switch) asks
                // again, and the same surface is re-provided at that size.
                glPipeline?.setCameraBufferSize(request.resolution.width, request.resolution.height)
                request.provideSurface(surface, ContextCompat.getMainExecutor(this)) { }
            },
        )
        return try {
            camera = if (displayPreview != null) {
                provider.bindToLifecycle(owner, cameraSelector(), encoderFeed, displayPreview)
            } else {
                provider.bindToLifecycle(owner, cameraSelector(), encoderFeed)
            }
            // A rebind resets the torch; the session state is what the last
            // control set.
            camera?.cameraControl?.enableTorch(torchOn)
            true
        } catch (t: Throwable) {
            camera = null
            false
        }
    }

    /**
     * Pins the capture frame rate to the session fps. An open-ended range
     * would let the AE run the sensor at 15 fps in the dark, which the
     * encoder cannot tell from a healthy stream.
     */
    @OptIn(ExperimentalCamera2Interop::class)
    private fun lockCaptureFps(builder: Preview.Builder) {
        val (low, high) = CameraGeometry.captureFpsRange(fps)
        Camera2Interop.Extender(builder)
            .setCaptureRequestOption(
                CaptureRequest.CONTROL_AE_TARGET_FPS_RANGE,
                Range(low, high),
            )
    }

    private fun cameraSelector(): CameraSelector =
        if (lens == CameraLens.FRONT) CameraSelector.DEFAULT_FRONT_CAMERA
        else CameraSelector.DEFAULT_BACK_CAMERA

    private fun resolutionSelector(tier: CameraTier): ResolutionSelector =
        ResolutionSelector.Builder()
            .setResolutionStrategy(
                ResolutionStrategy(
                    Size(tier.width, tier.height),
                    ResolutionStrategy.FALLBACK_RULE_CLOSEST_HIGHER_THEN_LOWER,
                ),
            )
            .build()

    /**
     * The rotation baked into the stream: the bound camera's sensor
     * orientation against the display rotation, for an upright image.
     * Computed once at bind; never recomputed mid-session.
     */
    private fun defaultRotation(): Int {
        val sensorOrientation = camera?.cameraInfo?.sensorRotationDegrees
            ?: DEFAULT_SENSOR_ORIENTATION
        return CameraGeometry.streamRotation(
            sensorOrientationDeg = sensorOrientation,
            displayRotationDeg = displayRotationDeg(),
            front = lens == CameraLens.FRONT,
        )
    }

    /** Version-safe read of the projection result intent on API 24 through 35. */
    @Suppress("DEPRECATION")
    private fun projectionDataFrom(intent: Intent): Intent? =
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
            intent.getParcelableExtra(EXTRA_PROJECTION_RESULT_DATA, Intent::class.java)
        } else {
            intent.getParcelableExtra(EXTRA_PROJECTION_RESULT_DATA)
        }

    /**
     * The display's rotation in degrees. A service has no window to ask, so
     * the default display is queried directly; its rotation is one of the
     * four surface rotations.
     */
    private fun displayRotationDeg(): Int {
        val display = getSystemService(DisplayManager::class.java)
            ?.getDisplay(Display.DEFAULT_DISPLAY) ?: return 0
        return display.rotation * 90
    }

    // -------------------------------------------------------------- writer

    /**
     * Opens the sender pipe. The request body streams sealed frames as they
     * are produced; the relay answers only after the receiver drained the
     * pipe, so a returned response — whatever its status — means the stream
     * is over. [LiveConnection] keeps TCP_NODELAY and bounds connection and
     * write stalls while leaving the long-lived response read unbounded.
     */
    private fun startWriter() {
        val host = relayHost ?: return
        val token = relayToken ?: return
        val key = camKey ?: return
        val sessionId = sessionId ?: return
        val body = object : RequestBody() {
            override fun contentType(): MediaType = OCTET_STREAM

            override fun isOneShot(): Boolean = true

            override fun writeTo(sink: BufferedSink) {
                fun writeFrame(frame: ByteArray) {
                    // Close the race between the post-receive check and this
                    // write: configuration always precedes the current frame.
                    pendingCsd.getAndSet(null)?.let { pending ->
                        if (pending !== frame) writeFrame(pending)
                    }
                    // Assign the AAD index at write time: it counts frames
                    // that actually left the phone, in order, without gaps.
                    val index = sentFrames.getAndIncrement()
                    val sealed = if (screenShare) {
                        ScreenStream.sealFrame(key, sessionId, index, frame)
                    } else {
                        CameraStream.sealFrame(key, sessionId, index, frame)
                    }
                    sink.write(sealed)
                    sink.flush()
                    adaptiveStepUpMaybe()
                }
                while (true) {
                    // Configuration precedes the next access unit even when it
                    // arrives while the writer is suspended on an empty queue.
                    pendingCsd.getAndSet(null)?.let { writeFrame(it) }
                    val frame = runBlocking { framePacer.receive() }
                    pendingCsd.getAndSet(null)?.let { writeFrame(it) }
                    writeFrame(frame)
                }
            }
        }
        val request = Request.Builder()
            .url(CameraStream.senderPipeUrl(host, sessionId))
            .header("X-Gaur-Token", token)
            .post(body)
            .build()
        // Live video gets its own socket: see LiveConnection for why sharing
        // OkHttp's pool with the chunk transport stalled the stream.
        val call = LiveConnection.client.newCall(request)
        writerCall = call
        writerJob = serviceScope.launch(Dispatchers.IO) {
            try {
                call.execute().use { response ->
                    Log.i(TAG, "Camera pipe for request $requestId finished: HTTP ${response.code}")
                }
            } catch (c: CancellationException) {
                throw c
            } catch (t: Throwable) {
                // Socket close, relay hang-up, 504 rendezvous timeout, 409:
                // every end of the pipe lands here. The ids are logged, the
                // payload never.
                Log.i(TAG, "Camera pipe for request $requestId ended: ${t.javaClass.simpleName}")
            } finally {
                stopSession()
            }
        }
    }

    // ------------------------------------------------------------- control

    /**
     * Applies one validated `cam_control`. The manager has already matched
     * the request id and session id against the live lease, so every action
     * here belongs to the current session. The desktop and the in-app
     * screen differ only in how they arrive: both end in the same apply
     * functions, and none of them send anything on the wire.
     */
    internal fun applyControl(control: CameraControl) {
        mainHandler.post {
            when (control.action) {
                CameraAction.TORCH -> applyTorch(control.on == true)
                CameraAction.LENS -> applyLensFlip()
                CameraAction.TIER -> control.tier?.let { applyTier(it) }
                CameraAction.STOP -> stopSession()
                CameraAction.PING, CameraAction.PONG -> Unit
                CameraAction.LATENCY -> {
                    val delayMs = control.delayMs
                    val rttMs = control.rttMs
                    if (delayMs != null && rttMs != null) applyLatency(delayMs, rttMs)
                }
            }
        }
    }

    /** Torch: a camera-only change; no encoder, no rebind, no restart. */
    private fun applyTorch(on: Boolean) {
        if (screenShare) return
        if (stopping.get() || !sessionReady) return
        if (on == torchOn) return
        torchOn = on
        runCatching { camera?.cameraControl?.enableTorch(torchOn) }
        CameraSessionState.torchChanged(torchOn)
    }

    /** Flips the lens; a brief rebind hitch is expected and fine. */
    private fun applyLensFlip() {
        if (screenShare) return
        if (stopping.get() || !sessionReady) return
        lens = if (lens == CameraLens.FRONT) CameraLens.BACK else CameraLens.FRONT
        CameraSessionState.lensChanged(lens)
        rebindCamera()
    }

    /**
     * Tier change: a new encoder at the rotation-aware dimensions, then a
     * rebind (the resolution selector follows the tier). The old codec stops
     * first (no more old-tier frames enter), the queued frames are
     * discarded, so the new csd lands in an empty queue — the csd is never
     * the dropped frame. The desktop decodes the new csd in-band and
     * reconfigures; the brief hitch is fine.
     */
    private fun applyTier(newTier: CameraTier) {
        if (stopping.get() || !sessionReady) return
        if (newTier == tier) return
        tier = newTier
        CameraSessionState.tierChanged(tier)
        restartEncoder()
        rebindCamera()
    }

    /**
     * Fps change: the encoder restarts at the new frame rate and doubled
     * bitrate, and the rebind re-pins the AE target range to the new fps.
     */
    private fun applyFps(newFps: Int) {
        if (stopping.get() || !sessionReady) return
        if (!CameraGeometry.isSupportedFps(newFps) || newFps == fps) return
        fps = newFps
        CameraSessionState.fpsChanged(fps)
        restartEncoder()
        rebindCamera()
    }

    /**
     * Rotation change: only the encoder and the GL window rebuild — the
     * swapped dimensions live on the encoder surface, while the camera
     * keeps feeding the same sensor-native buffer into the same
     * SurfaceTexture. [deg] is rounded to a quarter turn.
     */
    private fun applyRotation(deg: Int) {
        if (stopping.get() || !sessionReady) return
        val quarter = CameraGeometry.roundToQuarterTurn(deg)
        if (quarter == rotationDeg) return
        rotationDeg = quarter
        glPipeline?.setRotation(quarter)
        CameraSessionState.rotationChanged(quarter)
        restartEncoder()
    }

    /**
     * Aspect change: pure GL — the crop or letterbox is recomputed on the
     * next frame against the same camera buffer and encoder window. No
     * encoder restart, no rebind; the change is visible immediately.
     */
    private fun applyAspect(newAspect: CameraGeometry.CameraAspect) {
        if (stopping.get() || !sessionReady) return
        if (newAspect == aspect) return
        aspect = newAspect
        glPipeline?.setAspect(aspect)
        CameraSessionState.aspectChanged(aspect)
    }

    /** Unbinds and rebinds the camera (lens switch, tier or fps change). */
    private fun rebindCamera() {
        if (screenShare) {
            // The VirtualDisplay keeps feeding the GL stage across encoder
            // generations; only its output dimensions change with the tier.
            glPipeline?.setCameraBufferSize(screenWidth, screenHeight)
            return
        }
        val provider = cameraProvider ?: return
        if (!bindCamera(provider, displayPreview)) {
            Log.w(TAG, "Camera rebind failed; stopping session")
            stopSession()
        }
    }

    /**
     * Stops the live codec and starts a new one at the current tier, fps,
     * and rotation, then rebuilds the GL window surface around it. The GL
     * pipeline and its SurfaceTexture persist, so the camera keeps
     * receiving. The old window is dropped first, so a frame arriving
     * mid-restart never draws onto a dead encoder surface.
     */
    private fun restartEncoder() {
        encoderGeneration++
        try {
            glPipeline?.detachEncoderSurface()
        } catch (t: Throwable) {
            Log.w(TAG, "Camera GL detach failed: ${t.javaClass.simpleName}; stopping session")
            stopSession()
            return
        }
        runCatching { codec?.stop() }
        runCatching { codec?.release() }
        codec = null
        encoderSurface = null
        encoderThread?.quitSafely()
        encoderThread = null
        drainFrameQueue()
        try {
            startEncoder()
        } catch (t: Throwable) {
            Log.w(TAG, "Camera encoder restart failed: ${t.javaClass.simpleName}")
            stopSession()
            return
        }
        val surface = encoderSurface ?: return
        try {
            glPipeline?.attachEncoderSurface(surface)
        } catch (t: Throwable) {
            Log.w(TAG, "Camera GL attach failed: ${t.javaClass.simpleName}; stopping session")
            stopSession()
        }
    }

    /** Discards stale frames left in the queue (tier, fps, or rotation change). */
    private fun drainFrameQueue() = framePacer.drain()

    // ------------------------------------------------------ local preview

    /**
     * Binds a second, display Preview use case next to the encoder-feeding
     * one, so the user can watch the stream locally. Main thread only
     * (CameraX binding requirement); false when the device refuses
     * PREVIEW+PREVIEW — the stream continues and the UI shows a placeholder
     * instead.
     */
    internal fun attachPreview(view: PreviewView): Boolean {
        if (screenShare) return false
        if (Looper.myLooper() != mainHandler.looper) {
            Log.w(TAG, "attachPreview called off the main thread; ignored")
            return false
        }
        if (stopping.get() || !sessionReady) return false
        val provider = cameraProvider ?: return false
        val existing = displayPreview
        if (existing != null) {
            // A returning screen swaps the provider on the bound use case;
            // the camera group does not change.
            existing.setSurfaceProvider(view.surfaceProvider)
            return true
        }
        val preview = Preview.Builder()
            .setResolutionSelector(resolutionSelector(tier))
            .build()
        preview.setSurfaceProvider(view.surfaceProvider)
        displayPreview = preview
        if (!bindCamera(provider, preview)) {
            // No use case group binds at all; the session is over.
            stopSession()
            return false
        }
        // bindCamera drops the display preview when the combination is
        // refused; the UI reads the false and keeps the stream visible.
        return displayPreview != null
    }

    /**
     * Unbinds the display Preview and rebinds the encoder-feeding one alone.
     * Main thread; a no-op when no preview is attached or the session is
     * already stopping.
     */
    internal fun detachPreview() {
        if (Looper.myLooper() != mainHandler.looper) {
            mainHandler.post { detachPreview() }
            return
        }
        val preview = displayPreview ?: return
        displayPreview = null
        preview.setSurfaceProvider(null)
        if (stopping.get()) return
        val provider = cameraProvider ?: return
        if (!bindCamera(provider, displayPreview = null)) {
            Log.w(TAG, "Camera rebind without the local preview failed; stopping session")
            stopSession()
        }
    }

    // ------------------------------------------------------------- teardown

    /**
     * The single entry point for every end of the session. Idempotent and
     * safe from any thread; the work happens on the main thread.
     */
    private fun stopSession(notifyPeer: Boolean = false) {
        if (notifyPeer) peerStopRequested = true
        if (stopping.getAndSet(true)) return
        mainHandler.post { teardown() }
    }

    /**
     * Releases the request slot, stops the camera, the GL stage, the
     * encoder, closes the pipe, and removes the notification. The camera
     * unbinds first so no frame can reach the GL stage while it releases;
     * the slot is released only after [requestId] is read, so the manager
     * can free exactly this lease.
     */
    private fun teardown() {
        if (tornDown.getAndSet(true)) return
        sessionReady = false
        latencyFeedbackActive = false
        lastLatencyReportAt = 0L
        lastLatencyStepAt = 0L
        lastSyncRequestAt = 0L
        latencyRecovery.reset()
        writerJob?.cancel()
        writerJob = null
        writerCall?.cancel()
        writerCall = null
        linkWatchJob?.cancel()
        linkWatchJob = null
        framePacer.close()
        runCatching { virtualDisplay?.release() }
        virtualDisplay = null
        runCatching { projectionCallback?.let { callback -> mediaProjection?.unregisterCallback(callback) } }
        projectionCallback = null
        runCatching { mediaProjection?.stop() }
        mediaProjection = null
        // Invalidates any late encoder callback before the codec goes away.
        encoderGeneration++
        // Unbind the camera first: with the use cases gone no new frame can
        // arrive at the GL stage while it releases.
        runCatching { cameraProvider?.unbindAll() }
        cameraProvider = null
        camera = null
        runCatching { glPipeline?.release() }
        glPipeline = null
        runCatching { codec?.stop() }
        runCatching { codec?.release() }
        codec = null
        encoderSurface = null
        encoderThread?.quitSafely()
        encoderThread = null
        displayPreview = null
        lifecycleOwner?.destroy()
        lifecycleOwner = null
        val rid = requestId
        val sid = sessionId
        val requester = requesterId
        val controlKind = if (screenShare) "screen_control" else "cam_control"
        val notifyPeer = peerStopRequested
        peerStopRequested = false
        requestId = null
        sessionId = null
        relayToken = null
        camKey = null
        projectionData = null
        projectionResultCode = 0
        screenWidth = 0
        screenHeight = 0
        screenDpi = 0
        screenShare = false
        timestampsEnabled = false
        if (rid != null) {
            if (notifyPeer && sid != null) {
                RelayManager.onLocalCameraSessionEnded(applicationContext, rid, requester, sid, controlKind)
            } else {
                RelayManager.onCameraSessionEnded(applicationContext, rid)
            }
        }
        // The stream's state stopped being true here. A prompt from a second
        // origin can still be inside its 120 s window while this session
        // ends, so the phase yields back to what the prompts say: pending
        // again if one is waiting, idle otherwise.
        val waitingPrompt = RelayManager.pendingCameraRequest.value
        if (waitingPrompt != null) {
            CameraSessionState.sessionEndedWithPrompt(
                requesterName = waitingPrompt.requesterName,
                requesterOriginId = waitingPrompt.requesterOriginId,
            )
        } else {
            CameraSessionState.reset()
        }
        stopForeground(STOP_FOREGROUND_REMOVE)
        stopSelf()
    }

    /**
     * Meets the foreground-service contract before any slow work. The camera
     * type needs the CAMERA runtime permission; when the system denies the
     * start (the Android 14+ while-in-use rule bites the auto-accept path,
     * which has no notification tap), the session ends cleanly instead of
     * crashing.
     */
    private fun startForegroundCompat(): Boolean {
        val notification = CameraRequestNotifications.buildStreamNotification(
            this,
            requesterName.ifBlank { requesterId },
            screenShare,
        )
        val placed = runCatching {
            when {
                screenShare && Build.VERSION.SDK_INT >= Build.VERSION_CODES.UPSIDE_DOWN_CAKE -> {
                    startForeground(
                        CameraRequestNotifications.STREAM_NOTIFICATION_ID,
                        notification,
                        ServiceInfo.FOREGROUND_SERVICE_TYPE_MEDIA_PROJECTION,
                    )
                }
                !screenShare && Build.VERSION.SDK_INT >= Build.VERSION_CODES.R -> {
                    startForeground(
                        CameraRequestNotifications.STREAM_NOTIFICATION_ID,
                        notification,
                        ServiceInfo.FOREGROUND_SERVICE_TYPE_CAMERA,
                    )
                }
                else -> startForeground(CameraRequestNotifications.STREAM_NOTIFICATION_ID, notification)
            }
        }
        if (placed.isFailure) {
            Log.w(TAG, "Camera foreground start denied: ${placed.exceptionOrNull()?.javaClass?.simpleName}")
            stopSession()
            return false
        }
        return true
    }

    /**
     * Minimal lifecycle owner so CameraX can bind to the service itself: the
     * registry is started in [onCreate] and destroyed in teardown, so an
     * unbind can never race a destroyed lifecycle.
     */
    private class ServiceLifecycleOwner : LifecycleOwner {
        private val registry = LifecycleRegistry(this)

        init {
            registry.handleLifecycleEvent(Lifecycle.Event.ON_CREATE)
            registry.handleLifecycleEvent(Lifecycle.Event.ON_START)
        }

        override val lifecycle: Lifecycle get() = registry

        fun destroy() {
            registry.handleLifecycleEvent(Lifecycle.Event.ON_DESTROY)
        }
    }

    companion object {
        private const val TAG = "CameraStreamService"

        /** Bounded frame queue; the pinned phone pacing. */
        private const val FRAME_QUEUE_CAPACITY = 2

        /** HEVC i-frame cadence, seconds. */
        /**
         * Keyframe cadence. This is integer seconds on Android, so 1 is the
         * floor. It sets the recovery time after any loss: a dropped frame
         * corrupts everything until the next IDR, so a 2 s cadence means up to
         * two seconds of smeared picture after a single stall, while 1 s halves
         * that at a negligible bitrate cost on a live stream that is already
         * CBR.
         */
        private const val IFRAME_INTERVAL_SECONDS = 1

        /** MediaCodec.BUFFER_FLAG_SYNC_FRAME's stable value, without the deprecated API reference. */
        private const val SYNC_FRAME_FLAG = 1

        /** The usual back sensor; only used if the bound camera reports none. */
        private const val DEFAULT_SENSOR_ORIENTATION = 90

        private val OCTET_STREAM: MediaType = "application/octet-stream".toMediaType()

        const val ACTION_START = "dev.gaurish.outlinelite.action.CAMERA_STREAM_START"
        const val ACTION_STOP = "dev.gaurish.outlinelite.action.CAMERA_STREAM_STOP"
        const val EXTRA_REQUEST_ID = "request_id"
        const val EXTRA_SESSION_ID = "session_id"
        const val EXTRA_REQUESTER_ID = "requester_id"
        const val EXTRA_REQUESTER_NAME = "requester_name"
        const val EXTRA_REQUESTER_ORIGIN_ID = "requester_origin_id"
        const val EXTRA_SCREEN_SHARE = "screen_share"
        const val EXTRA_PROJECTION_RESULT_CODE = "projection_result_code"
        const val EXTRA_PROJECTION_RESULT_DATA = "projection_result_data"
        const val EXTRA_CLOCK_SYNC = "clock_sync"

        @Volatile
        private var activeService: CameraStreamService? = null

        /** Ephemeral reply target for session-bound clock pings. */
        internal val currentRequesterId: String
            get() = activeService?.requesterId.orEmpty()

        /**
         * Starts one live session. The accept path runs inside a
         * notification-action tap, the user interaction that exempts the
         * phone from the Android 14+ camera-FGS background-start restriction.
         */
        fun start(
            context: Context,
            requestId: String,
            sessionId: String,
            requesterId: String,
            requesterName: String,
            requesterOriginId: String,
            clockSync: Boolean = false,
        ): Boolean = runCatching {
            val intent = Intent(context, CameraStreamService::class.java)
                .setAction(ACTION_START)
                .putExtra(EXTRA_REQUEST_ID, requestId)
                .putExtra(EXTRA_SESSION_ID, sessionId)
                .putExtra(EXTRA_REQUESTER_ID, requesterId)
                .putExtra(EXTRA_REQUESTER_NAME, requesterName)
                .putExtra(EXTRA_REQUESTER_ORIGIN_ID, requesterOriginId)
                .putExtra(EXTRA_CLOCK_SYNC, clockSync)
            ContextCompat.startForegroundService(context, intent)
            true
        }.getOrDefault(false)

        /** Starts a screen session with the user's MediaProjection consent. */
        fun startScreen(
            context: Context,
            requestId: String,
            sessionId: String,
            requesterId: String,
            requesterName: String,
            requesterOriginId: String,
            resultCode: Int,
            resultData: Intent,
        ): Boolean = runCatching {
            val intent = Intent(context, CameraStreamService::class.java)
                .setAction(ACTION_START)
                .putExtra(EXTRA_REQUEST_ID, requestId)
                .putExtra(EXTRA_SESSION_ID, sessionId)
                .putExtra(EXTRA_REQUESTER_ID, requesterId)
                .putExtra(EXTRA_REQUESTER_NAME, requesterName)
                .putExtra(EXTRA_REQUESTER_ORIGIN_ID, requesterOriginId)
                .putExtra(EXTRA_SCREEN_SHARE, true)
                .putExtra(EXTRA_PROJECTION_RESULT_CODE, resultCode)
                .putExtra(EXTRA_PROJECTION_RESULT_DATA, resultData)
            ContextCompat.startForegroundService(context, intent)
            true
        }.getOrDefault(false)

        /** Stops the live session, whatever it is; there is at most one. */
        fun stop(context: Context) {
            runCatching {
                context.startService(
                    Intent(context, CameraStreamService::class.java).setAction(ACTION_STOP),
                )
            }
        }

        /**
         * Routes a validated control to the live service. False (dropped
         * silently) when no session is running — the manager has already
         * matched the request and session ids against the live lease.
         */
        fun dispatchControl(control: CameraControl): Boolean {
            val service = activeService ?: return false
            return runCatching {
                service.applyControl(control)
                true
            }.getOrDefault(false)
        }

        /** Applies a local tier change to the live session; false when none is live. */
        fun setTier(tier: CameraTier): Boolean =
            dispatchLocal { service -> service.mainHandler.post { service.applyTier(tier) } }

        /** Applies a local fps change (30 or 60); false when none is live. */
        fun setFps(fps: Int): Boolean =
            dispatchLocal { service -> service.mainHandler.post { service.applyFps(fps) } }

        /** Flips the lens of the live session; false when none is live. */
        fun toggleLens(): Boolean =
            dispatchLocal { service -> service.mainHandler.post { service.applyLensFlip() } }

        /** Sets the torch of the live session; false when none is live. */
        fun setTorch(on: Boolean): Boolean =
            dispatchLocal { service -> service.mainHandler.post { service.applyTorch(on) } }

        /** Rotates the live session to a quarter turn; false when none is live. */
        fun setRotation(deg: Int): Boolean =
            dispatchLocal { service -> service.mainHandler.post { service.applyRotation(deg) } }

        /** Sets the aspect handling of the live session; false when none is live. */
        fun setAspect(aspect: CameraGeometry.CameraAspect): Boolean =
            dispatchLocal { service -> service.mainHandler.post { service.applyAspect(aspect) } }

        /**
         * Binds the local display Preview of the live session; false when
         * none is live or the device refuses the second Preview use case.
         */
        fun attachPreview(view: PreviewView): Boolean {
            val service = activeService ?: return false
            return runCatching { service.attachPreview(view) }.getOrDefault(false)
        }

        /** Unbinds the local display Preview; a no-op when none is live. */
        fun detachPreview() {
            val service = activeService ?: return
            runCatching {
                if (Looper.myLooper() == service.mainHandler.looper) {
                    service.detachPreview()
                } else {
                    service.mainHandler.post { service.detachPreview() }
                }
            }
        }

        /** Posts [block] to the live service's main thread; false when none is live. */
        private fun dispatchLocal(block: (CameraStreamService) -> Unit): Boolean {
            val service = activeService ?: return false
            return runCatching {
                block(service)
                true
            }.getOrDefault(false)
        }
    }
}

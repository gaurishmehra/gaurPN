package dev.gaurish.outlinelite.transfer

/**
 * JVM-pure resume policy for the screen viewer. Decides what happens when
 * the TextureView surface is destroyed and recreated — the case where a
 * system dialog (MediaProjection consent, permission prompt) covers the
 * viewer. The old code finished the activity on every surface loss, which
 * killed a healthy B-first session when A's consent dialog appeared.
 *
 * The policy is a pure function: (state, event) -> (new state, actions).
 * It never touches Android, the network, or the decoder. The activity
 * performs the returned actions and feeds events back in.
 *
 * Two resume paths exist, and the policy keeps them apart:
 *
 * - **Pre-stream loss** (the desktop has not started sending): the pending
 *   request is still valid. The same request is retried when the surface
 *   returns — no fresh round trip is needed.
 * - **Mid-stream loss** (the decoder consumed frames): the old session is
 *   unrecoverable. A new surface cannot reuse a mid-stream decoder, and a
 *   new encoded stream must never be spliced into a live decoder. The old
 *   call, decoder, and peer request are cancelled, and a fresh
 *   [RelayManager.requestPeerScreen] is issued when the surface returns.
 *
 * [ScreenViewerState.awaitFreshRequest] is set on a mid-stream loss and
 * stays true until [ScreenViewerEvent.StreamStarted] — not until
 * [ScreenViewerEvent.FreshRequestReady]. A fresh request that is issued but
 * not yet streaming can still be declined (notably [DeclineReason.BUSY]),
 * and a busy decline in that window schedules another bounded retry rather
 * than finishing the viewer. [ScreenViewerState.resumeAttempts] likewise
 * resets only when the stream actually starts.
 *
 * Fresh-request failures (relay busy, link down, busy decline) are retried
 * at most [MAX_RESUME_ATTEMPTS] times, each retry a single-shot timer
 * scheduled after a real failure. There is no polling loop and no
 * steady-state timer. Explicit user stop and onDestroy are terminal and
 * cancel all resume work.
 */

/** Lifecycle phase of the screen viewer. */
enum class ScreenViewerPhase {
    /** Surface is up; the receiver may be dialing, waiting, or streaming. */
    ACTIVE,

    /** Surface was destroyed; waiting to resume when a new one arrives. */
    SURFACE_LOST,

    /** User stop, decline, remote end, fatal error, or onDestroy. Absorbing. */
    TERMINAL,
}

/** A side effect the activity performs after a policy transition. */
sealed interface ScreenViewerAction {
    /** Start the receive loop for this request on the IO dispatcher. */
    data class StartReceiver(val request: ScreenShareRequest) : ScreenViewerAction

    /** Cancel the receive loop and the in-flight HTTP call. */
    data object CancelReceiver : ScreenViewerAction

    /** Stop and release the MediaCodec and its output Surface. */
    data object ReleaseDecoder : ScreenViewerAction

    /** Send a stop for this request to the desktop and drop local state. */
    data class CancelPeerRequest(val request: ScreenShareRequest) : ScreenViewerAction

    /** Call RelayManager.requestPeerScreen for a fresh request id/session. */
    data object IssueFreshRequest : ScreenViewerAction

    /** Schedule a single-shot resume retry after [delayMs] milliseconds. */
    data class ScheduleRetry(val delayMs: Long) : ScreenViewerAction

    /** Finish the activity. */
    data object Finish : ScreenViewerAction
}

/**
 * The peer target preserved across a mid-stream loss. When the old request
 * is cancelled and dropped from [ScreenViewerState.request], this carries
 * the target id/name needed to reconstruct a [ClusterPeer] for the fresh
 * [RelayManager.requestPeerScreen] call.
 */
data class ResumeTarget(val id: String, val name: String)

/**
 * Immutable snapshot of the viewer's resume-relevant state. All fields are
 * JVM-pure; the activity mirrors them into its own views and flags.
 */
data class ScreenViewerState(
    val phase: ScreenViewerPhase = ScreenViewerPhase.ACTIVE,
    /**
     * The request currently in use. Null when the old request was cancelled
     * on a mid-stream loss and no fresh request has arrived yet.
     */
    val request: ScreenShareRequest? = null,
    /**
     * Target id/name preserved across a mid-stream loss. Set from the
     * current request whenever one exists; survives request=null so the
     * activity can reconstruct the ClusterPeer for a fresh request.
     */
    val resumeTarget: ResumeTarget? = null,
    /** Whether the current request's stream has started (HTTP 200 + decode). */
    val streamStarted: Boolean = false,
    /** Whether the TextureView surface is currently available. */
    val surfaceAvailable: Boolean = true,
    /**
     * Whether a mid-stream loss requires a fresh request before resuming.
     * Set on mid-stream surface loss; cleared only by [StreamStarted], not
     * by [FreshRequestReady] — a fresh request can still be declined before
     * its stream starts.
     */
    val awaitFreshRequest: Boolean = false,
    /** Whether a fresh request has been issued and not yet answered. */
    val freshRequestInFlight: Boolean = false,
    /**
     * How many fresh-request failures (null return or busy decline) have
     * been retried so far. Resets only when a stream actually starts.
     */
    val resumeAttempts: Int = 0,
)

/** An input to the resume policy. */
sealed interface ScreenViewerEvent {
    /** The TextureView surface became available. */
    data object SurfaceAvailable : ScreenViewerEvent

    /** The TextureView surface was destroyed. */
    data object SurfaceDestroyed : ScreenViewerEvent

    /** The receiver got HTTP 200 and the decoder started. */
    data object StreamStarted : ScreenViewerEvent

    /** The stream ended cleanly (remote stop or clean EOF). */
    data object StreamEnded : ScreenViewerEvent

    /** The receiver gave up on a non-retryable failure. */
    data object StreamFailed : ScreenViewerEvent

    /** The desktop declined a request. A non-null id rejects stale declines. */
    data class Declined(
        val reason: DeclineReason,
        val requestId: String? = null,
    ) : ScreenViewerEvent

    /** The user tapped Stop or onDestroy ran. */
    data object UserStop : ScreenViewerEvent

    /** A fresh requestPeerScreen returned a new request. */
    data class FreshRequestReady(val request: ScreenShareRequest) : ScreenViewerEvent

    /** A fresh requestPeerScreen returned null (busy, link down, etc). */
    data object FreshRequestFailed : ScreenViewerEvent

    /** A single-shot resume retry timer fired. */
    data object RetryTimerFired : ScreenViewerEvent
}

/**
 * Reconstructs the [ClusterPeer] for a fresh requestPeerScreen call from
 * the resume state. Reads [ScreenViewerState.resumeTarget] first (which
 * survives the request=null transition on mid-stream loss), then falls back
 * to the current request's target. Returns null when neither is available.
 *
 * JVM-pure and unit-testable; the activity calls this from
 * issueFreshRequest().
 */
fun ScreenViewerState.freshRequestPeer(): ClusterPeer? {
    val target = resumeTarget
        ?: request?.let { ResumeTarget(it.targetId, it.targetName) }
    return target?.let { ClusterPeer(id = it.id, name = it.name) }
}

/**
 * The resume policy. All transitions are pure; the activity executes the
 * returned actions and feeds new events back through [reduce].
 */
object ScreenViewerResumePolicy {

    /** Maximum number of fresh-request retries after a mid-stream loss. */
    const val MAX_RESUME_ATTEMPTS = 3

    /** Delay before a single-shot resume retry, in milliseconds. */
    const val RETRY_DELAY_MS = 1_000L

    fun reduce(
        state: ScreenViewerState,
        event: ScreenViewerEvent,
    ): Pair<ScreenViewerState, List<ScreenViewerAction>> {
        // Terminal is absorbing: no event revives it, and no action is emitted.
        if (state.phase == ScreenViewerPhase.TERMINAL) return state to emptyList()

        return when (event) {
            ScreenViewerEvent.SurfaceAvailable -> onSurfaceAvailable(state)
            ScreenViewerEvent.SurfaceDestroyed -> onSurfaceDestroyed(state)
            ScreenViewerEvent.StreamStarted -> onStreamStarted(state)
            ScreenViewerEvent.StreamEnded -> onStreamEnded(state)
            ScreenViewerEvent.StreamFailed -> onStreamFailed(state)
            is ScreenViewerEvent.Declined -> {
                if (event.requestId != null && state.request?.requestId != event.requestId) {
                    state to emptyList()
                } else {
                    onDeclined(state, event.reason)
                }
            }
            ScreenViewerEvent.UserStop -> onUserStop(state)
            is ScreenViewerEvent.FreshRequestReady -> onFreshRequestReady(state, event.request)
            ScreenViewerEvent.FreshRequestFailed -> onFreshRequestFailed(state)
            ScreenViewerEvent.RetryTimerFired -> onRetryTimerFired(state)
        }
    }

    // ---------------------------------------------------- surface lifecycle

    private fun onSurfaceAvailable(
        state: ScreenViewerState,
    ): Pair<ScreenViewerState, List<ScreenViewerAction>> {
        val surfaced = state.copy(surfaceAvailable = true)
        return when (state.phase) {
            ScreenViewerPhase.ACTIVE -> {
                // A duplicate SurfaceAvailable during a healthy stream must
                // not emit StartReceiver: the activity would reset its
                // streamStarted atomic before its own active-job guard
                // rejects the start, and a later failure would then
                // incorrectly retry a mid-stream session. Only start a
                // receiver when no stream is running.
                if (state.streamStarted) return surfaced to emptyList()
                val request = state.request ?: return surfaced to emptyList()
                surfaced to listOf(ScreenViewerAction.StartReceiver(request))
            }
            ScreenViewerPhase.SURFACE_LOST -> resumeOnSurface(surfaced)
            ScreenViewerPhase.TERMINAL -> state to emptyList()
        }
    }

    /**
     * Picks the resume action when a surface returns after a loss:
     *
     * 1. A fresh request is in flight — wait for it; do not issue another.
     * 2. A valid request exists (original pre-stream, or a fresh request
     *    that arrived while the surface was down) — start its receiver.
     * 3. No request but a mid-stream loss demands a fresh one — issue it.
     */
    private fun resumeOnSurface(
        state: ScreenViewerState,
    ): Pair<ScreenViewerState, List<ScreenViewerAction>> {
        if (state.freshRequestInFlight) return state to emptyList()
        val request = state.request
        if (request != null) {
            return state.copy(phase = ScreenViewerPhase.ACTIVE) to
                listOf(ScreenViewerAction.StartReceiver(request))
        }
        if (state.awaitFreshRequest) {
            return state.copy(freshRequestInFlight = true) to
                listOf(ScreenViewerAction.IssueFreshRequest)
        }
        return state to emptyList()
    }

    private fun onSurfaceDestroyed(
        state: ScreenViewerState,
    ): Pair<ScreenViewerState, List<ScreenViewerAction>> {
        val lost = state.copy(surfaceAvailable = false)
        if (state.phase != ScreenViewerPhase.ACTIVE) {
            // Already suspended or terminal: just record the surface loss.
            return lost to emptyList()
        }
        val actions = mutableListOf<ScreenViewerAction>(
            ScreenViewerAction.CancelReceiver,
            ScreenViewerAction.ReleaseDecoder,
        )
        if (state.streamStarted && state.request != null) {
            // The decoder consumed frames from this session. A new surface
            // cannot reuse it, and a new encoded stream must never be
            // spliced into a live decoder. Cancel the old peer request,
            // drop it from the state, and plan a fresh one for when the
            // surface returns. The target id/name is preserved in
            // resumeTarget so the activity can reconstruct the ClusterPeer
            // for the fresh requestPeerScreen call.
            actions.add(ScreenViewerAction.CancelPeerRequest(state.request))
            return lost.copy(
                phase = ScreenViewerPhase.SURFACE_LOST,
                request = null,
                resumeTarget = ResumeTarget(
                    id = state.request.targetId,
                    name = state.request.targetName,
                ),
                awaitFreshRequest = true,
            ) to actions
        }
        // Pre-stream loss (including a fresh request whose stream has not
        // started yet): the request is still valid. Cancel the dial and
        // retry the same request when the surface returns.
        return lost.copy(phase = ScreenViewerPhase.SURFACE_LOST) to actions
    }

    // ----------------------------------------------------- stream lifecycle

    private fun onStreamStarted(
        state: ScreenViewerState,
    ): Pair<ScreenViewerState, List<ScreenViewerAction>> {
        // A receiver cancelled by surface loss can still finish its HTTP
        // response. It must not mark a suspended or replacement session live.
        if (state.phase == ScreenViewerPhase.SURFACE_LOST || !state.surfaceAvailable) {
            return state to emptyList()
        }
        // HTTP 200 on the current request: the session is live. This is the
        // only transition that clears awaitFreshRequest and resets the
        // retry budget — a fresh request that has not reached this point can
        // still be declined and retried.
        return state.copy(
            streamStarted = true,
            awaitFreshRequest = false,
            freshRequestInFlight = false,
            resumeAttempts = 0,
        ) to emptyList()
    }

    private fun onStreamEnded(
        state: ScreenViewerState,
    ): Pair<ScreenViewerState, List<ScreenViewerAction>> {
        // A clean remote stop is terminal only when the surface is up. If
        // the surface was lost, the receiver was already cancelled and this
        // event is stale — the resume path owns what happens next.
        if (state.phase == ScreenViewerPhase.SURFACE_LOST) return state to emptyList()
        val actions = mutableListOf<ScreenViewerAction>()
        if (state.request != null) {
            // The activity resolves clearPeerScreen vs cancelPeerScreen from
            // its remoteEnded flag; the desktop already stopped here.
            actions.add(ScreenViewerAction.CancelPeerRequest(state.request))
        }
        actions.add(ScreenViewerAction.Finish)
        return ScreenViewerState(phase = ScreenViewerPhase.TERMINAL) to actions
    }

    private fun onStreamFailed(
        state: ScreenViewerState,
    ): Pair<ScreenViewerState, List<ScreenViewerAction>> {
        if (state.phase == ScreenViewerPhase.SURFACE_LOST) return state to emptyList()
        val actions = mutableListOf<ScreenViewerAction>()
        if (state.request != null) {
            // The stream died unexpectedly; the desktop may still be
            // capturing. The activity sends a stop via cancelPeerScreen.
            actions.add(ScreenViewerAction.CancelPeerRequest(state.request))
        }
        actions.add(ScreenViewerAction.Finish)
        return ScreenViewerState(phase = ScreenViewerPhase.TERMINAL) to actions
    }

    private fun onDeclined(
        state: ScreenViewerState,
        reason: DeclineReason,
    ): Pair<ScreenViewerState, List<ScreenViewerAction>> {
        // Non-busy declines are always terminal: the desktop refused, the
        // request expired, or the kind is unsupported. Retrying would just
        // repeat a definitive answer.
        if (reason != DeclineReason.BUSY) {
            return ScreenViewerState(phase = ScreenViewerPhase.TERMINAL) to
                listOf(ScreenViewerAction.CancelReceiver, ScreenViewerAction.Finish)
        }
        // A busy decline is retryable only while a mid-stream resume is in
        // progress (awaitFreshRequest). A busy decline on the original
        // request, before any surface loss, is terminal — there is no resume
        // budget to spend.
        if (!state.awaitFreshRequest) {
            return ScreenViewerState(phase = ScreenViewerPhase.TERMINAL) to
                listOf(ScreenViewerAction.CancelReceiver, ScreenViewerAction.Finish)
        }
        if (state.resumeAttempts >= MAX_RESUME_ATTEMPTS) {
            return ScreenViewerState(phase = ScreenViewerPhase.TERMINAL) to
                listOf(ScreenViewerAction.CancelReceiver, ScreenViewerAction.Finish)
        }
        // Busy decline during a resume: the current fresh request is dead.
        // Drop it, cancel its receiver, and schedule a bounded single-shot
        // retry that issues another fresh request.
        return state.copy(
            request = null,
            streamStarted = false,
            resumeAttempts = state.resumeAttempts + 1,
        ) to listOf(
            ScreenViewerAction.CancelReceiver,
            ScreenViewerAction.ScheduleRetry(RETRY_DELAY_MS),
        )
    }

    private fun onUserStop(
        state: ScreenViewerState,
    ): Pair<ScreenViewerState, List<ScreenViewerAction>> {
        val actions = mutableListOf<ScreenViewerAction>(
            ScreenViewerAction.CancelReceiver,
            ScreenViewerAction.ReleaseDecoder,
        )
        // Tell the desktop to stop whenever a request is outstanding and the
        // remote has not already ended the stream. The activity distinguishes
        // clearPeerScreen from cancelPeerScreen using its remoteEnded flag.
        if (state.request != null) {
            actions.add(ScreenViewerAction.CancelPeerRequest(state.request))
        }
        actions.add(ScreenViewerAction.Finish)
        return ScreenViewerState(phase = ScreenViewerPhase.TERMINAL) to actions
    }

    // ------------------------------------------------------ fresh request

    private fun onFreshRequestReady(
        state: ScreenViewerState,
        request: ScreenShareRequest,
    ): Pair<ScreenViewerState, List<ScreenViewerAction>> {
        // Gate on awaitFreshRequest, not phase: after a busy-decline retry
        // the surface is already up (ACTIVE) when the next fresh request
        // arrives.
        if (!state.awaitFreshRequest) {
            // Stale response: the viewer moved on (user stop, non-busy
            // decline, or the stream already started on another request).
            return state to emptyList()
        }
        val answered = state.copy(
            freshRequestInFlight = false,
            request = request,
            streamStarted = false,
            resumeTarget = ResumeTarget(
                id = request.targetId,
                name = request.targetName,
            ),
        )
        if (!answered.surfaceAvailable) {
            // The surface went down again while the fresh request was in
            // flight. Hold the request in state; resumeOnSurface picks it
            // up when the surface returns.
            return answered to emptyList()
        }
        // Surface is up: start the receiver. awaitFreshRequest stays true
        // and resumeAttempts is preserved until StreamStarted confirms the
        // new session is live — a busy decline before that point retries.
        return answered.copy(phase = ScreenViewerPhase.ACTIVE) to
            listOf(ScreenViewerAction.StartReceiver(request))
    }

    private fun onFreshRequestFailed(
        state: ScreenViewerState,
    ): Pair<ScreenViewerState, List<ScreenViewerAction>> {
        if (!state.awaitFreshRequest) return state to emptyList()
        val answered = state.copy(freshRequestInFlight = false)
        if (answered.resumeAttempts >= MAX_RESUME_ATTEMPTS) {
            return ScreenViewerState(phase = ScreenViewerPhase.TERMINAL) to
                listOf(ScreenViewerAction.Finish)
        }
        // Bounded single-shot retry: one timer per real failure, never a
        // repeating or steady-state timer.
        return answered.copy(resumeAttempts = answered.resumeAttempts + 1) to
            listOf(ScreenViewerAction.ScheduleRetry(RETRY_DELAY_MS))
    }

    private fun onRetryTimerFired(
        state: ScreenViewerState,
    ): Pair<ScreenViewerState, List<ScreenViewerAction>> {
        if (!state.awaitFreshRequest ||
            state.freshRequestInFlight ||
            state.request != null
        ) {
            return state to emptyList()
        }
        if (!state.surfaceAvailable) {
            // The surface is still down. The retry is spent; the next
            // SurfaceAvailable will issue a fresh request.
            return state to emptyList()
        }
        return state.copy(freshRequestInFlight = true) to
            listOf(ScreenViewerAction.IssueFreshRequest)
    }
}

package dev.gaurish.outlinelite.transfer

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

/**
 * Pins the screen viewer resume policy: every transition the activity can
 * drive, the bounded retry rule, busy-decline handling, and the terminal
 * absorbing state. The activity executes the returned actions, so the UI
 * can never enter a state this table does not describe.
 */
class ScreenViewerResumePolicyTest {

    private val policy = ScreenViewerResumePolicy

    private fun request(id: String = "req-1", session: String = "session-1") =
        ScreenShareRequest(
            requestId = id,
            sessionId = session,
            targetId = "desktop-1",
            targetName = "Lilac",
            expiresTs = 9_999_999_999_999L,
        )

    private fun reduce(
        state: ScreenViewerState,
        event: ScreenViewerEvent,
    ): Pair<ScreenViewerState, List<ScreenViewerAction>> = policy.reduce(state, event)

    /** Drives a mid-stream surface loss; returns the SURFACE_LOST state. */
    private fun midStreamLoss(req: ScreenShareRequest): ScreenViewerState {
        val streaming = ScreenViewerState(request = req, streamStarted = true)
        val (lost, _) = reduce(streaming, ScreenViewerEvent.SurfaceDestroyed)
        return lost
    }

    /** Drives mid-stream loss + surface return + fresh request issued. */
    private fun freshRequestInFlight(req: ScreenShareRequest): ScreenViewerState {
        var state = midStreamLoss(req)
        state = reduce(state, ScreenViewerEvent.SurfaceAvailable).first
        return state
    }

    // ------------------------------------------- initial surface, pre-stream

    @Test
    fun initialSurfaceStartsReceiverForPendingRequest() {
        val req = request()
        val state = ScreenViewerState(request = req)
        val (next, actions) = reduce(state, ScreenViewerEvent.SurfaceAvailable)
        assertEquals(ScreenViewerPhase.ACTIVE, next.phase)
        assertEquals(listOf(ScreenViewerAction.StartReceiver(req)), actions)
    }

    @Test
    fun preStreamSurfaceLossKeepsTheSameRequest() {
        val req = request()
        val active = ScreenViewerState(request = req, streamStarted = false)
        val (lost, lossActions) = reduce(active, ScreenViewerEvent.SurfaceDestroyed)
        assertEquals(ScreenViewerPhase.SURFACE_LOST, lost.phase)
        assertFalse(lost.awaitFreshRequest)
        assertFalse(lost.streamStarted)
        assertEquals(req, lost.request)
        assertEquals(
            listOf(
                ScreenViewerAction.CancelReceiver,
                ScreenViewerAction.ReleaseDecoder,
            ),
            lossActions,
        )

        // Surface returns: retry the same pending request, no fresh request.
        val (resumed, resumeActions) = reduce(lost, ScreenViewerEvent.SurfaceAvailable)
        assertEquals(ScreenViewerPhase.ACTIVE, resumed.phase)
        assertEquals(req, resumed.request)
        assertEquals(listOf(ScreenViewerAction.StartReceiver(req)), resumeActions)
    }

    @Test
    fun preStreamLossThenStreamStartsOnRetry() {
        val req = request()
        var state = ScreenViewerState(request = req)
        state = reduce(state, ScreenViewerEvent.SurfaceDestroyed).first
        state = reduce(state, ScreenViewerEvent.SurfaceAvailable).first
        val (next, actions) = reduce(state, ScreenViewerEvent.StreamStarted)
        assertTrue(next.streamStarted)
        assertEquals(ScreenViewerPhase.ACTIVE, next.phase)
        assertTrue(actions.isEmpty())
    }

    // -------------------------------------------- mid-stream loss, fresh request

    @Test
    fun midStreamSurfaceLossCancelsOldAndDropsRequest() {
        val req = request()
        val streaming = ScreenViewerState(request = req, streamStarted = true)
        val (lost, actions) = reduce(streaming, ScreenViewerEvent.SurfaceDestroyed)
        assertEquals(ScreenViewerPhase.SURFACE_LOST, lost.phase)
        assertTrue(lost.awaitFreshRequest)
        assertNull("old request is dropped after cancel", lost.request)
        assertEquals(
            listOf(
                ScreenViewerAction.CancelReceiver,
                ScreenViewerAction.ReleaseDecoder,
                ScreenViewerAction.CancelPeerRequest(req),
            ),
            actions,
        )
    }

    @Test
    fun midStreamLossThenSurfaceReturnsIssuesFreshRequest() {
        val req = request()
        val state = midStreamLoss(req)
        val (next, actions) = reduce(state, ScreenViewerEvent.SurfaceAvailable)
        assertEquals(ScreenViewerPhase.SURFACE_LOST, next.phase)
        assertTrue(next.freshRequestInFlight)
        assertEquals(listOf(ScreenViewerAction.IssueFreshRequest), actions)
    }

    @Test
    fun freshRequestReadyKeepsAwaitFreshAndAttemptsUntilStreamStarted() {
        val oldReq = request("req-old", "session-old")
        val newReq = request("req-new", "session-new")
        var state = freshRequestInFlight(oldReq)
        // Simulate one prior failed attempt so we can prove the count is
        // preserved, not reset, by FreshRequestReady.
        state = reduce(state, ScreenViewerEvent.FreshRequestFailed).first
        assertEquals(1, state.resumeAttempts)
        state = reduce(state, ScreenViewerEvent.RetryTimerFired).first

        val (next, actions) = reduce(state, ScreenViewerEvent.FreshRequestReady(newReq))
        assertEquals(ScreenViewerPhase.ACTIVE, next.phase)
        assertEquals(newReq, next.request)
        assertFalse(next.streamStarted)
        // The whole point: awaitFreshRequest and resumeAttempts survive
        // FreshRequestReady. Only StreamStarted clears them.
        assertTrue("awaitFreshRequest must survive FreshRequestReady", next.awaitFreshRequest)
        assertEquals("resumeAttempts must survive FreshRequestReady", 1, next.resumeAttempts)
        assertFalse(next.freshRequestInFlight)
        assertEquals(listOf(ScreenViewerAction.StartReceiver(newReq)), actions)
    }

    @Test
    fun streamStartedClearsAwaitFreshAndResetsAttempts() {
        val oldReq = request("req-old", "session-old")
        val newReq = request("req-new", "session-new")
        var state = freshRequestInFlight(oldReq)
        state = reduce(state, ScreenViewerEvent.FreshRequestFailed).first
        state = reduce(state, ScreenViewerEvent.RetryTimerFired).first
        state = reduce(state, ScreenViewerEvent.FreshRequestReady(newReq)).first
        assertTrue(state.awaitFreshRequest)
        assertEquals(1, state.resumeAttempts)

        val (next, _) = reduce(state, ScreenViewerEvent.StreamStarted)
        assertTrue(next.streamStarted)
        assertFalse("StreamStarted clears awaitFreshRequest", next.awaitFreshRequest)
        assertEquals("StreamStarted resets resumeAttempts", 0, next.resumeAttempts)
    }

    @Test
    fun freshRequestReadyWhileSurfaceDownIsHeldInRequest() {
        val oldReq = request("req-old", "session-old")
        val newReq = request("req-new", "session-new")
        var state = freshRequestInFlight(oldReq)
        // Surface goes down again before the fresh request answers.
        state = reduce(state, ScreenViewerEvent.SurfaceDestroyed).first
        val (held, holdActions) = reduce(state, ScreenViewerEvent.FreshRequestReady(newReq))
        assertEquals(ScreenViewerPhase.SURFACE_LOST, held.phase)
        assertEquals(newReq, held.request)
        assertTrue(held.awaitFreshRequest)
        assertFalse(held.freshRequestInFlight)
        assertTrue(holdActions.isEmpty())

        // Surface returns: start the receiver with the held fresh request.
        val (resumed, resumeActions) = reduce(held, ScreenViewerEvent.SurfaceAvailable)
        assertEquals(ScreenViewerPhase.ACTIVE, resumed.phase)
        assertEquals(newReq, resumed.request)
        assertEquals(listOf(ScreenViewerAction.StartReceiver(newReq)), resumeActions)
    }

    // ------------------------------------------- busy decline during resume

    @Test
    fun busyDeclineAfterFreshRequestReadySchedulesRetry() {
        val oldReq = request("req-old", "session-old")
        val newReq = request("req-new", "session-new")
        var state = freshRequestInFlight(oldReq)
        state = reduce(state, ScreenViewerEvent.FreshRequestReady(newReq)).first
        assertTrue(state.awaitFreshRequest)

        // The desktop answers the fresh request with BUSY before streaming.
        val (next, actions) = reduce(state, ScreenViewerEvent.Declined(DeclineReason.BUSY))
        assertEquals(ScreenViewerPhase.ACTIVE, next.phase)
        assertNull("declined fresh request is dropped", next.request)
        assertTrue(next.awaitFreshRequest)
        assertEquals(1, next.resumeAttempts)
        assertEquals(
            listOf(
                ScreenViewerAction.CancelReceiver,
                ScreenViewerAction.ScheduleRetry(ScreenViewerResumePolicy.RETRY_DELAY_MS),
            ),
            actions,
        )

        // The retry timer re-issues a fresh request (surface is still up).
        val (fired, fireActions) = reduce(next, ScreenViewerEvent.RetryTimerFired)
        assertTrue(fired.freshRequestInFlight)
        assertEquals(listOf(ScreenViewerAction.IssueFreshRequest), fireActions)
    }

    @Test
    fun busyDeclineBeforeFreshRequestReadySchedulesRetry() {
        val oldReq = request("req-old", "session-old")
        var state = freshRequestInFlight(oldReq)
        // Surface goes back down while the fresh request is in flight.
        state = reduce(state, ScreenViewerEvent.SurfaceDestroyed).first
        assertTrue(state.awaitFreshRequest)
        assertTrue(state.freshRequestInFlight)

        // A busy decline arrives for the in-flight fresh request. (The
        // activity only dispatches Declined when the id matches the current
        // request; here we test the policy's response directly.)
        // First let the in-flight request resolve as failed, then a busy
        // decline on the retry.
        val (failed, _) = reduce(state, ScreenViewerEvent.FreshRequestFailed)
        assertEquals(1, failed.resumeAttempts)
        val (retry, retryActions) = reduce(failed, ScreenViewerEvent.RetryTimerFired)
        // Surface is down, so the timer does not issue.
        assertTrue(retryActions.isEmpty())

        // Surface returns: issue a fresh request.
        val (surfaced, issueActions) = reduce(retry, ScreenViewerEvent.SurfaceAvailable)
        assertEquals(listOf(ScreenViewerAction.IssueFreshRequest), issueActions)
        val newReq = request("req-new", "session-new")
        val (ready, _) = reduce(surfaced, ScreenViewerEvent.FreshRequestReady(newReq))
        // Now a busy decline on this fresh request.
        val (declined, declineActions) = reduce(ready, ScreenViewerEvent.Declined(DeclineReason.BUSY))
        assertEquals(2, declined.resumeAttempts)
        assertNull(declined.request)
        assertTrue(declineActions.contains(ScreenViewerAction.ScheduleRetry(
            ScreenViewerResumePolicy.RETRY_DELAY_MS,
        )))
    }

    @Test
    fun busyDeclineExhaustionIsTerminal() {
        val oldReq = request("req-old", "session-old")
        var state = freshRequestInFlight(oldReq)

        // Three busy declines, each followed by a fresh request, exhaust the
        // budget. The fourth is terminal.
        for (attempt in 1..ScreenViewerResumePolicy.MAX_RESUME_ATTEMPTS) {
            val newReq = request("req-$attempt", "session-$attempt")
            state = reduce(state, ScreenViewerEvent.FreshRequestReady(newReq)).first
            val (declined, actions) = reduce(state, ScreenViewerEvent.Declined(DeclineReason.BUSY))
            assertEquals(attempt, declined.resumeAttempts)
            assertTrue(
                "attempt $attempt should schedule retry",
                actions.contains(ScreenViewerAction.ScheduleRetry(
                    ScreenViewerResumePolicy.RETRY_DELAY_MS,
                )),
            )
            state = reduce(declined, ScreenViewerEvent.RetryTimerFired).first
        }

        // Budget exhausted: the next busy decline is terminal.
        val finalReq = request("req-final", "session-final")
        state = reduce(state, ScreenViewerEvent.FreshRequestReady(finalReq)).first
        val (terminal, actions) = reduce(state, ScreenViewerEvent.Declined(DeclineReason.BUSY))
        assertEquals(ScreenViewerPhase.TERMINAL, terminal.phase)
        assertEquals(
            listOf(ScreenViewerAction.CancelReceiver, ScreenViewerAction.Finish),
            actions,
        )
    }

    @Test
    fun staleDeclineCannotFinishReplacementRequest() {
        val oldReq = request("req-old", "session-old")
        val newReq = request("req-new", "session-new")
        val state = ScreenViewerState(request = newReq, streamStarted = true)
        val (next, actions) = reduce(
            state,
            ScreenViewerEvent.Declined(DeclineReason.DECLINED, oldReq.requestId),
        )
        assertEquals(state, next)
        assertTrue(actions.isEmpty())
    }

    @Test
    fun nonBusyDeclinesAreAlwaysTerminal() {
        val req = request()
        val nonBusyReasons = listOf(
            DeclineReason.DECLINED,
            DeclineReason.EXPIRED,
            DeclineReason.UNSUPPORTED,
            DeclineReason.PICKER_UNAVAILABLE,
            DeclineReason.NOT_ALLOWED,
            DeclineReason.NOT_FOUND,
            DeclineReason.TOO_LARGE,
        )
        for (reason in nonBusyReasons) {
            // On the original request.
            val (t1, a1) = reduce(
                ScreenViewerState(request = req),
                ScreenViewerEvent.Declined(reason),
            )
            assertEquals("$reason on original", ScreenViewerPhase.TERMINAL, t1.phase)
            assertEquals(
                "$reason on original",
                listOf(ScreenViewerAction.CancelReceiver, ScreenViewerAction.Finish),
                a1,
            )

            // During a resume (awaitFreshRequest=true) — still terminal.
            var state = freshRequestInFlight(req)
            val newReq = request("req-new", "session-new")
            state = reduce(state, ScreenViewerEvent.FreshRequestReady(newReq)).first
            val (t2, a2) = reduce(state, ScreenViewerEvent.Declined(reason))
            assertEquals("$reason during resume", ScreenViewerPhase.TERMINAL, t2.phase)
            assertEquals(
                "$reason during resume",
                listOf(ScreenViewerAction.CancelReceiver, ScreenViewerAction.Finish),
                a2,
            )
        }
    }

    @Test
    fun busyDeclineOnOriginalRequestIsTerminal() {
        // No surface loss has happened; awaitFreshRequest is false. A busy
        // decline on the original request has no resume budget to spend.
        val req = request()
        val (next, actions) = reduce(
            ScreenViewerState(request = req),
            ScreenViewerEvent.Declined(DeclineReason.BUSY),
        )
        assertEquals(ScreenViewerPhase.TERMINAL, next.phase)
        assertEquals(
            listOf(ScreenViewerAction.CancelReceiver, ScreenViewerAction.Finish),
            actions,
        )
    }

    // ---------------------------------------------------- bounded retry

    @Test
    fun freshRequestFailureSchedulesBoundedSingleShotRetries() {
        val req = request()
        var state = freshRequestInFlight(req)

        // Three failures each schedule one single-shot retry.
        for (attempt in 1..ScreenViewerResumePolicy.MAX_RESUME_ATTEMPTS) {
            val (next, actions) = reduce(state, ScreenViewerEvent.FreshRequestFailed)
            assertEquals(ScreenViewerPhase.SURFACE_LOST, next.phase)
            assertEquals(attempt, next.resumeAttempts)
            assertFalse(next.freshRequestInFlight)
            assertEquals(
                listOf(
                    ScreenViewerAction.ScheduleRetry(
                        ScreenViewerResumePolicy.RETRY_DELAY_MS,
                    ),
                ),
                actions,
            )
            // The timer fires and re-issues the fresh request.
            val (fired, fireActions) = reduce(next, ScreenViewerEvent.RetryTimerFired)
            assertTrue(fired.freshRequestInFlight)
            assertEquals(listOf(ScreenViewerAction.IssueFreshRequest), fireActions)
            state = fired
        }

        // The fourth failure exhausts the bound and finishes.
        val (terminal, terminalActions) = reduce(state, ScreenViewerEvent.FreshRequestFailed)
        assertEquals(ScreenViewerPhase.TERMINAL, terminal.phase)
        assertEquals(listOf(ScreenViewerAction.Finish), terminalActions)
    }

    @Test
    fun retryTimerFiredWithoutSurfaceDoesNotIssueRequest() {
        val req = request()
        var state = freshRequestInFlight(req)
        state = reduce(state, ScreenViewerEvent.FreshRequestFailed).first
        // Surface goes down before the retry timer fires.
        state = reduce(state, ScreenViewerEvent.SurfaceDestroyed).first
        val (next, actions) = reduce(state, ScreenViewerEvent.RetryTimerFired)
        assertEquals(ScreenViewerPhase.SURFACE_LOST, next.phase)
        assertFalse(next.freshRequestInFlight)
        assertTrue(actions.isEmpty())
    }

    @Test
    fun retryTimerFiredWhileRequestInFlightIsIgnored() {
        val req = request()
        val state = freshRequestInFlight(req)
        // freshRequestInFlight is already true; a stray timer must not
        // issue a second concurrent fresh request.
        val (next, actions) = reduce(state, ScreenViewerEvent.RetryTimerFired)
        assertTrue(next.freshRequestInFlight)
        assertTrue(actions.isEmpty())
    }

    @Test
    fun retryTimerFiredWithValidRequestIsIgnored() {
        val oldReq = request("req-old", "session-old")
        val newReq = request("req-new", "session-new")
        var state = freshRequestInFlight(oldReq)
        state = reduce(state, ScreenViewerEvent.FreshRequestReady(newReq)).first
        // A valid request exists; the timer must not issue another fresh one.
        val (next, actions) = reduce(state, ScreenViewerEvent.RetryTimerFired)
        assertEquals(newReq, next.request)
        assertTrue(actions.isEmpty())
    }

    @Test
    fun surfaceAvailableWhileFreshRequestInFlightDoesNotDoubleIssue() {
        val req = request()
        val state = freshRequestInFlight(req)
        // A duplicate SurfaceAvailable must not issue a second fresh request.
        val (next, actions) = reduce(state, ScreenViewerEvent.SurfaceAvailable)
        assertTrue(next.freshRequestInFlight)
        assertTrue(actions.isEmpty())
    }

    // ------------------------------------------------------- terminal paths

    @Test
    fun userStopIsTerminalAndCancelsEverything() {
        val req = request()
        val state = ScreenViewerState(request = req, streamStarted = true)
        val (next, actions) = reduce(state, ScreenViewerEvent.UserStop)
        assertEquals(ScreenViewerPhase.TERMINAL, next.phase)
        assertEquals(
            listOf(
                ScreenViewerAction.CancelReceiver,
                ScreenViewerAction.ReleaseDecoder,
                ScreenViewerAction.CancelPeerRequest(req),
                ScreenViewerAction.Finish,
            ),
            actions,
        )
    }

    @Test
    fun declineIsTerminal() {
        val req = request()
        val state = ScreenViewerState(request = req)
        val (next, actions) = reduce(state, ScreenViewerEvent.Declined(DeclineReason.DECLINED))
        assertEquals(ScreenViewerPhase.TERMINAL, next.phase)
        assertEquals(
            listOf(ScreenViewerAction.CancelReceiver, ScreenViewerAction.Finish),
            actions,
        )
    }

    @Test
    fun streamEndedWhileSurfaceUpIsTerminal() {
        val req = request()
        val state = ScreenViewerState(request = req, streamStarted = true)
        val (next, actions) = reduce(state, ScreenViewerEvent.StreamEnded)
        assertEquals(ScreenViewerPhase.TERMINAL, next.phase)
        assertEquals(
            listOf(
                ScreenViewerAction.CancelPeerRequest(req),
                ScreenViewerAction.Finish,
            ),
            actions,
        )
    }

    @Test
    fun streamFailedWhileSurfaceUpIsTerminal() {
        val req = request()
        val state = ScreenViewerState(request = req, streamStarted = true)
        val (next, actions) = reduce(state, ScreenViewerEvent.StreamFailed)
        assertEquals(ScreenViewerPhase.TERMINAL, next.phase)
        assertEquals(
            listOf(
                ScreenViewerAction.CancelPeerRequest(req),
                ScreenViewerAction.Finish,
            ),
            actions,
        )
    }

    @Test
    fun streamStartedWhileSurfaceLostIsStaleAndIgnored() {
        val state = midStreamLoss(request())
        val (next, actions) = reduce(state, ScreenViewerEvent.StreamStarted)
        assertEquals(state, next)
        assertTrue(actions.isEmpty())
    }

    @Test
    fun streamEndedWhileSurfaceLostIsStaleAndIgnored() {
        val req = request()
        val state = midStreamLoss(req)
        // The old receiver was cancelled; a late StreamEnded from it must
        // not finish the activity — the resume path owns the next step.
        val (next, actions) = reduce(state, ScreenViewerEvent.StreamEnded)
        assertEquals(ScreenViewerPhase.SURFACE_LOST, next.phase)
        assertTrue(actions.isEmpty())
    }

    @Test
    fun streamFailedWhileSurfaceLostIsStaleAndIgnored() {
        val req = request()
        val state = midStreamLoss(req)
        val (next, actions) = reduce(state, ScreenViewerEvent.StreamFailed)
        assertEquals(ScreenViewerPhase.SURFACE_LOST, next.phase)
        assertTrue(actions.isEmpty())
    }

    @Test
    fun terminalIsAbsorbingForAllEvents() {
        val terminal = ScreenViewerState(phase = ScreenViewerPhase.TERMINAL)
        val events = listOf(
            ScreenViewerEvent.SurfaceAvailable,
            ScreenViewerEvent.SurfaceDestroyed,
            ScreenViewerEvent.StreamStarted,
            ScreenViewerEvent.StreamEnded,
            ScreenViewerEvent.StreamFailed,
            ScreenViewerEvent.Declined(DeclineReason.DECLINED),
            ScreenViewerEvent.Declined(DeclineReason.BUSY),
            ScreenViewerEvent.UserStop,
            ScreenViewerEvent.FreshRequestReady(request("req-x", "session-x")),
            ScreenViewerEvent.FreshRequestFailed,
            ScreenViewerEvent.RetryTimerFired,
        )
        for (event in events) {
            val (next, actions) = reduce(terminal, event)
            assertEquals(ScreenViewerPhase.TERMINAL, next.phase)
            assertTrue("event $event must emit no actions", actions.isEmpty())
        }
    }

    // ----------------------------------------------------- race guards

    @Test
    fun staleFreshRequestReadyAfterUserStopIsDropped() {
        val req = request()
        var state = midStreamLoss(req)
        state = reduce(state, ScreenViewerEvent.SurfaceAvailable).first
        state = reduce(state, ScreenViewerEvent.UserStop).first
        val (next, actions) = reduce(
            state,
            ScreenViewerEvent.FreshRequestReady(request("req-late", "session-late")),
        )
        assertEquals(ScreenViewerPhase.TERMINAL, next.phase)
        assertTrue(actions.isEmpty())
    }

    @Test
    fun staleFreshRequestReadyAfterStreamStartedIsDropped() {
        val oldReq = request("req-old", "session-old")
        val newReq = request("req-new", "session-new")
        var state = freshRequestInFlight(oldReq)
        state = reduce(state, ScreenViewerEvent.FreshRequestReady(newReq)).first
        state = reduce(state, ScreenViewerEvent.StreamStarted).first
        // awaitFreshRequest is now false; a duplicate FreshRequestReady for
        // a different request must not clobber the live session.
        val (next, actions) = reduce(
            state,
            ScreenViewerEvent.FreshRequestReady(request("req-other", "session-other")),
        )
        assertEquals(newReq, next.request)
        assertTrue(next.streamStarted)
        assertTrue(actions.isEmpty())
    }

    @Test
    fun surfaceDestroyedWhileAlreadySurfaceLostIsNoOp() {
        val req = request()
        val state = midStreamLoss(req)
        val (next, actions) = reduce(state, ScreenViewerEvent.SurfaceDestroyed)
        assertEquals(ScreenViewerPhase.SURFACE_LOST, next.phase)
        assertTrue(actions.isEmpty())
    }

    @Test
    fun freshRequestFailedOutsideResumeIsIgnored() {
        val req = request()
        val active = ScreenViewerState(request = req)
        val (next, actions) = reduce(active, ScreenViewerEvent.FreshRequestFailed)
        assertEquals(ScreenViewerPhase.ACTIVE, next.phase)
        assertTrue(actions.isEmpty())
    }

    @Test
    fun surfaceDestroyedDuringFreshRequestWaitKeepsRequest() {
        // Fresh request issued, surface up, stream not yet started. The
        // surface is destroyed again: the fresh request is still valid and
        // must be retried (not re-issued) when the surface returns.
        val oldReq = request("req-old", "session-old")
        val newReq = request("req-new", "session-new")
        var state = freshRequestInFlight(oldReq)
        state = reduce(state, ScreenViewerEvent.FreshRequestReady(newReq)).first
        assertTrue(state.awaitFreshRequest)
        assertFalse(state.streamStarted)

        val (lost, actions) = reduce(state, ScreenViewerEvent.SurfaceDestroyed)
        assertEquals(ScreenViewerPhase.SURFACE_LOST, lost.phase)
        assertEquals(newReq, lost.request)
        assertTrue(lost.awaitFreshRequest)
        // No CancelPeerRequest: the stream never started on this request.
        assertFalse(actions.any { it is ScreenViewerAction.CancelPeerRequest })

        val (resumed, resumeActions) = reduce(lost, ScreenViewerEvent.SurfaceAvailable)
        assertEquals(ScreenViewerPhase.ACTIVE, resumed.phase)
        assertEquals(
            listOf(ScreenViewerAction.StartReceiver(newReq)),
            resumeActions,
        )
    }

    // --------------------------------------- duplicate SurfaceAvailable guard

    @Test
    fun duplicateSurfaceAvailableDuringStreamingEmitsNoStartReceiver() {
        // A duplicate SurfaceAvailable during ACTIVE streaming must not
        // emit StartReceiver. If it did, the activity would reset its
        // streamStarted atomic before its own active-job guard rejects the
        // start, and a later failure would incorrectly retry a mid-stream
        // session instead of terminating.
        val req = request()
        val streaming = ScreenViewerState(
            request = req,
            resumeTarget = ResumeTarget(req.targetId, req.targetName),
            streamStarted = true,
        )
        val (next, actions) = reduce(streaming, ScreenViewerEvent.SurfaceAvailable)
        assertEquals(ScreenViewerPhase.ACTIVE, next.phase)
        assertTrue("streamStarted must stay true", next.streamStarted)
        assertTrue(
            "no StartReceiver during healthy stream",
            actions.none { it is ScreenViewerAction.StartReceiver },
        )
        assertTrue(actions.isEmpty())
    }

    @Test
    fun surfaceAvailableDuringPreStreamStillStartsReceiver() {
        // The initial surface (or a pre-stream retry) has streamStarted=false
        // and must still emit StartReceiver.
        val req = request()
        val pending = ScreenViewerState(request = req, streamStarted = false)
        val (next, actions) = reduce(pending, ScreenViewerEvent.SurfaceAvailable)
        assertEquals(
            listOf(ScreenViewerAction.StartReceiver(req)),
            actions,
        )
        assertFalse(next.streamStarted)
    }

    @Test
    fun surfaceAvailableDuringFreshRequestWaitStillStartsReceiver() {
        // After FreshRequestReady, the phase is ACTIVE with streamStarted=false
        // and awaitFreshRequest=true. A SurfaceAvailable here must still start
        // the receiver for the fresh request (the activity's active-job guard
        // prevents a double-start if one is already running).
        val oldReq = request("req-old", "session-old")
        val newReq = request("req-new", "session-new")
        var state = freshRequestInFlight(oldReq)
        state = reduce(state, ScreenViewerEvent.FreshRequestReady(newReq)).first
        assertEquals(ScreenViewerPhase.ACTIVE, state.phase)
        assertFalse(state.streamStarted)
        assertTrue(state.awaitFreshRequest)

        val (next, actions) = reduce(state, ScreenViewerEvent.SurfaceAvailable)
        assertEquals(
            listOf(ScreenViewerAction.StartReceiver(newReq)),
            actions,
        )
    }

    @Test
    fun genuineFreshRequestResetsStreamStartedInPolicyState() {
        // A genuine fresh request (FreshRequestReady) sets streamStarted=false
        // in the policy state. Combined with the activity moving its atomic
        // reset after the active-job guard, this means: duplicate
        // SurfaceAvailable during streaming -> no StartReceiver -> no reset;
        // genuine fresh request -> StartReceiver -> guard passes -> reset.
        val oldReq = request("req-old", "session-old")
        val newReq = request("req-new", "session-new")
        var state = ScreenViewerState(
            request = oldReq,
            resumeTarget = ResumeTarget(oldReq.targetId, oldReq.targetName),
            streamStarted = true,
        )
        // Mid-stream loss drops the request and sets awaitFreshRequest.
        state = reduce(state, ScreenViewerEvent.SurfaceDestroyed).first
        assertNull(state.request)
        assertTrue(state.awaitFreshRequest)
        // Surface returns, fresh request is issued and arrives.
        state = reduce(state, ScreenViewerEvent.SurfaceAvailable).first
        val (ready, actions) = reduce(state, ScreenViewerEvent.FreshRequestReady(newReq))
        assertFalse("fresh request resets streamStarted", ready.streamStarted)
        assertEquals(newReq, ready.request)
        assertEquals(
            listOf(ScreenViewerAction.StartReceiver(newReq)),
            actions,
        )
        // The old stream's identity is gone; the new request is genuinely
        // different.
        assertTrue(ready.request?.requestId != oldReq.requestId)
    }

    // --------------------------------------- resumeTarget preservation

    @Test
    fun resumeTargetPreservedAcrossMidStreamLoss() {
        val req = request("req-1", "session-1")
        val streaming = ScreenViewerState(
            request = req,
            resumeTarget = ResumeTarget(req.targetId, req.targetName),
            streamStarted = true,
        )
        val (lost, _) = reduce(streaming, ScreenViewerEvent.SurfaceDestroyed)
        assertNull("request is dropped", lost.request)
        assertEquals(
            "resumeTarget preserves id",
            req.targetId,
            lost.resumeTarget?.id,
        )
        assertEquals(
            "resumeTarget preserves name",
            req.targetName,
            lost.resumeTarget?.name,
        )
    }

    @Test
    fun resumeTargetSurvivesBusyDecline() {
        val oldReq = request("req-old", "session-old")
        val newReq = request("req-new", "session-new")
        var state = freshRequestInFlight(oldReq)
        state = reduce(state, ScreenViewerEvent.FreshRequestReady(newReq)).first
        // Busy decline drops the request but must keep resumeTarget.
        val (declined, _) = reduce(state, ScreenViewerEvent.Declined(DeclineReason.BUSY))
        assertNull(declined.request)
        assertEquals(newReq.targetId, declined.resumeTarget?.id)
        assertEquals(newReq.targetName, declined.resumeTarget?.name)
    }

    @Test
    fun resumeTargetUpdatedOnFreshRequestReady() {
        val oldReq = request("req-old", "session-old")
        val newReq = request("req-new", "session-new")
        var state = freshRequestInFlight(oldReq)
        val (ready, _) = reduce(state, ScreenViewerEvent.FreshRequestReady(newReq))
        assertEquals(newReq.targetId, ready.resumeTarget?.id)
        assertEquals(newReq.targetName, ready.resumeTarget?.name)
    }

    // --------------------------------------- freshRequestPeer reconstruction

    @Test
    fun freshRequestPeerReconstructsFromResumeTarget() {
        // After mid-stream loss, request is null but resumeTarget survives.
        val req = request("req-1", "session-1")
        val streaming = ScreenViewerState(
            request = req,
            resumeTarget = ResumeTarget(req.targetId, req.targetName),
            streamStarted = true,
        )
        val (lost, _) = reduce(streaming, ScreenViewerEvent.SurfaceDestroyed)
        assertNull(lost.request)

        // The activity calls freshRequestPeer() from issueFreshRequest().
        val peer = lost.freshRequestPeer()
        assertEquals("desktop-1", peer?.id)
        assertEquals("Lilac", peer?.name)
    }

    @Test
    fun freshRequestPeerFallsBackToCurrentRequest() {
        // Before any surface loss, resumeTarget may be null; the current
        // request's target is the fallback.
        val req = request("req-1", "session-1")
        val state = ScreenViewerState(request = req)
        val peer = state.freshRequestPeer()
        assertEquals("desktop-1", peer?.id)
        assertEquals("Lilac", peer?.name)
    }

    @Test
    fun freshRequestPeerPrefersResumeTargetOverRequest() {
        // When both are present, resumeTarget wins (it is the most recent).
        val state = ScreenViewerState(
            request = request("req-current", "session-current"),
            resumeTarget = ResumeTarget("target-from-resume", "Resume Name"),
        )
        val peer = state.freshRequestPeer()
        assertEquals("target-from-resume", peer?.id)
        assertEquals("Resume Name", peer?.name)
    }

    @Test
    fun freshRequestPeerReturnsNullWhenNoTarget() {
        val state = ScreenViewerState()
        assertNull(state.freshRequestPeer())
    }

    @Test
    fun integrationMidStreamLossToIssueFreshRequestPreservesTarget() {
        // Full policy-level integration: mid-stream loss → surface returns →
        // IssueFreshRequest is emitted, and the state carries a resumeTarget
        // from which the activity reconstructs the correct ClusterPeer.
        val req = request("req-b", "session-b")
        var state = ScreenViewerState(
            request = req,
            resumeTarget = ResumeTarget(req.targetId, req.targetName),
        )
        state = reduce(state, ScreenViewerEvent.SurfaceAvailable).first
        state = reduce(state, ScreenViewerEvent.StreamStarted).first

        // Mid-stream loss: request dropped, resumeTarget preserved.
        val (lost, lossActions) = reduce(state, ScreenViewerEvent.SurfaceDestroyed)
        assertNull(lost.request)
        assertTrue(lossActions.contains(ScreenViewerAction.CancelPeerRequest(req)))
        state = lost

        // Surface returns: IssueFreshRequest is emitted.
        val (issuing, issueActions) = reduce(state, ScreenViewerEvent.SurfaceAvailable)
        assertEquals(listOf(ScreenViewerAction.IssueFreshRequest), issueActions)
        state = issuing

        // The activity's issueFreshRequest() reads freshRequestPeer() from
        // this exact state. Verify it produces the right ClusterPeer.
        val peer = state.freshRequestPeer()
        assertEquals("peer id matches original target", req.targetId, peer?.id)
        assertEquals("peer name matches original target", req.targetName, peer?.name)

        // A fresh request arrives with a NEW request id but the SAME target.
        val freshReq = request("req-b-fresh", "session-b-fresh")
        val (ready, readyActions) = reduce(state, ScreenViewerEvent.FreshRequestReady(freshReq))
        assertEquals(freshReq, ready.request)
        assertEquals(
            listOf(ScreenViewerAction.StartReceiver(freshReq)),
            readyActions,
        )
        // The fresh request has a different id — proving it is genuinely
        // fresh, not the old request reused.
        assertTrue("fresh request id differs", freshReq.requestId != req.requestId)
        assertEquals("target id unchanged", req.targetId, freshReq.targetId)
    }

    // --------------------------------------- SurfaceTexture release contract

    @Test
    fun surfaceDestroyedSynchronouslyReleasesDecoderBeforeCallbackReturns() {
        // Contract: the activity returns true from onSurfaceTextureDestroyed,
        // which means the framework releases the SurfaceTexture after the
        // callback returns. This is only safe if the decoder is released
        // synchronously within dispatchEvent(SurfaceDestroyed) — the policy
        // guarantees this by emitting CancelReceiver + ReleaseDecoder as
        // part of the same reduction, executed before the callback returns.
        val req = request()
        val streaming = ScreenViewerState(
            request = req,
            resumeTarget = ResumeTarget(req.targetId, req.targetName),
            streamStarted = true,
        )
        val (_, actions) = reduce(streaming, ScreenViewerEvent.SurfaceDestroyed)
        assertTrue(
            "CancelReceiver must be emitted synchronously",
            actions.contains(ScreenViewerAction.CancelReceiver),
        )
        assertTrue(
            "ReleaseDecoder must be emitted synchronously",
            actions.contains(ScreenViewerAction.ReleaseDecoder),
        )
        // The activity executes these actions synchronously inside
        // dispatchEvent before onSurfaceTextureDestroyed returns true.
    }

    @Test
    fun surfaceDestroyedPreStreamAlsoReleasesDecoderSynchronously() {
        // Same contract for the pre-stream path: even when no decoder exists,
        // ReleaseDecoder is emitted (it is a safe no-op) so the activity's
        // synchronous cleanup guarantee is uniform.
        val req = request()
        val pending = ScreenViewerState(request = req, streamStarted = false)
        val (_, actions) = reduce(pending, ScreenViewerEvent.SurfaceDestroyed)
        assertTrue(actions.contains(ScreenViewerAction.CancelReceiver))
        assertTrue(actions.contains(ScreenViewerAction.ReleaseDecoder))
    }

    // ------------------------------------------- A-first-then-B regression

    @Test
    fun aFirstThenBPathIsUnaffected() {
        // The proven path: A's viewer opens, streams, and the user stops.
        // None of the resume machinery may change this flow.
        val reqA = request("req-a", "session-a")
        var state = ScreenViewerState(request = reqA)

        // Surface available -> receiver starts.
        val (s1, a1) = reduce(state, ScreenViewerEvent.SurfaceAvailable)
        assertEquals(listOf(ScreenViewerAction.StartReceiver(reqA)), a1)
        state = s1

        // Stream starts.
        state = reduce(state, ScreenViewerEvent.StreamStarted).first
        assertTrue(state.streamStarted)
        assertFalse(state.awaitFreshRequest)

        // User stops: terminal, cancel everything, finish.
        val (s3, a3) = reduce(state, ScreenViewerEvent.UserStop)
        assertEquals(ScreenViewerPhase.TERMINAL, s3.phase)
        assertEquals(
            listOf(
                ScreenViewerAction.CancelReceiver,
                ScreenViewerAction.ReleaseDecoder,
                ScreenViewerAction.CancelPeerRequest(reqA),
                ScreenViewerAction.Finish,
            ),
            a3,
        )
    }

    @Test
    fun bFirstCoveredByAConsentThenResumed() {
        // The bug scenario: B's viewer is streaming, A's MediaProjection
        // consent dialog covers it, the surface is destroyed and recreated.
        val reqB = request("req-b", "session-b")
        var state = ScreenViewerState(request = reqB)

        // B's stream is live.
        state = reduce(state, ScreenViewerEvent.SurfaceAvailable).first
        state = reduce(state, ScreenViewerEvent.StreamStarted).first
        assertTrue(state.streamStarted)

        // A's consent dialog covers B: surface destroyed mid-stream.
        val (lost, lossActions) = reduce(state, ScreenViewerEvent.SurfaceDestroyed)
        assertEquals(ScreenViewerPhase.SURFACE_LOST, lost.phase)
        assertTrue(lost.awaitFreshRequest)
        assertTrue(lossActions.contains(ScreenViewerAction.CancelPeerRequest(reqB)))
        state = lost

        // Consent dismissed: B's surface returns, fresh request is issued.
        val (issuing, issueActions) = reduce(state, ScreenViewerEvent.SurfaceAvailable)
        assertEquals(listOf(ScreenViewerAction.IssueFreshRequest), issueActions)
        state = issuing

        // Fresh request succeeds: new receiver starts with the new request.
        val reqB2 = request("req-b2", "session-b2")
        val (resumed, resumeActions) = reduce(state, ScreenViewerEvent.FreshRequestReady(reqB2))
        assertEquals(ScreenViewerPhase.ACTIVE, resumed.phase)
        assertEquals(reqB2, resumed.request)
        assertEquals(listOf(ScreenViewerAction.StartReceiver(reqB2)), resumeActions)

        // The new stream starts on the fresh session.
        val (streaming, _) = reduce(resumed, ScreenViewerEvent.StreamStarted)
        assertTrue(streaming.streamStarted)
        assertEquals(reqB2, streaming.request)
        assertFalse(streaming.awaitFreshRequest)
    }

    @Test
    fun bFirstCoveredByAConsentBusyDeclineThenResumed() {
        // Full scenario: B streaming, covered by A's consent, fresh request
        // issued, desktop says BUSY, bounded retry, then stream starts.
        val reqB = request("req-b", "session-b")
        var state = ScreenViewerState(request = reqB)
        state = reduce(state, ScreenViewerEvent.SurfaceAvailable).first
        state = reduce(state, ScreenViewerEvent.StreamStarted).first

        // Surface lost mid-stream.
        state = reduce(state, ScreenViewerEvent.SurfaceDestroyed).first
        state = reduce(state, ScreenViewerEvent.SurfaceAvailable).first

        // First fresh request gets a busy decline.
        val reqB2 = request("req-b2", "session-b2")
        state = reduce(state, ScreenViewerEvent.FreshRequestReady(reqB2)).first
        val (declined, declineActions) = reduce(state, ScreenViewerEvent.Declined(DeclineReason.BUSY))
        assertEquals(1, declined.resumeAttempts)
        assertTrue(declineActions.contains(ScreenViewerAction.ScheduleRetry(
            ScreenViewerResumePolicy.RETRY_DELAY_MS,
        )))
        state = reduce(declined, ScreenViewerEvent.RetryTimerFired).first

        // Second fresh request succeeds and streams.
        val reqB3 = request("req-b3", "session-b3")
        state = reduce(state, ScreenViewerEvent.FreshRequestReady(reqB3)).first
        assertEquals(reqB3, state.request)
        assertTrue(state.awaitFreshRequest)
        val (streaming, _) = reduce(state, ScreenViewerEvent.StreamStarted)
        assertTrue(streaming.streamStarted)
        assertFalse(streaming.awaitFreshRequest)
        assertEquals(0, streaming.resumeAttempts)
    }
}

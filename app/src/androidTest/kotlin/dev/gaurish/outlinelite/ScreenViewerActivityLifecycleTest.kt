package dev.gaurish.outlinelite

import android.os.SystemClock
import android.util.Log
import android.view.TextureView
import android.view.View
import android.view.ViewGroup
import androidx.lifecycle.Lifecycle
import androidx.test.core.app.ActivityScenario
import androidx.test.ext.junit.runners.AndroidJUnit4
import androidx.test.platform.app.InstrumentationRegistry
import dev.gaurish.outlinelite.transfer.ClusterPeer
import dev.gaurish.outlinelite.transfer.RelayConnection
import dev.gaurish.outlinelite.transfer.RelayManager
import dev.gaurish.outlinelite.transfer.ScreenShareRequest
import java.util.concurrent.atomic.AtomicBoolean
import kotlinx.coroutines.runBlocking
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertTrue
import org.junit.Assert.fail
import org.junit.Test
import org.junit.runner.RunWith

/** Exercises real TextureView destruction while a desktop stream is decoding. */
@RunWith(AndroidJUnit4::class)
class ScreenViewerActivityLifecycleTest {

    private data class Snapshot(
        val requestId: String?,
        val owner: Long,
        val decoderPresent: Boolean,
        val destroyed: Boolean,
    )

    @Test
    fun surfaceRecreationUsesFreshSessionsAndReleasesDecoder() {
        val context = InstrumentationRegistry.getInstrumentation().targetContext
        RelayManager.start(context)
        waitUntil("relay connection", 20_000L) { RelayConnection.isConnected }
        val request = runBlocking {
            RelayManager.requestPeerScreen(
                context,
                ClusterPeer(id = "lilac-76eef038", name = "Lilac"),
            )
        }
        assertNotNull("desktop screen request was not created", request)
        requireNotNull(request)

        var activityRef: ScreenViewerActivity? = null
        ActivityScenario.launch<ScreenViewerActivity>(
            ScreenViewerActivity.intent(context, request),
        ).use { scenario ->
            scenario.onActivity { activityRef = it }
            waitUntil("initial decoder", 20_000L) {
                val current = snapshot(scenario)
                if (current.destroyed) throw AssertionError("viewer destroyed before initial decoder")
                current.decoderPresent
            }

            repeat(3) { cycle ->
                val before = snapshot(scenario)
                assertTrue("cycle $cycle had no active decoder", before.decoderPresent)
                recreateTexture(scenario)
                waitUntil("fresh session after cycle $cycle", 25_000L) {
                    val current = snapshot(scenario)
                    if (current.destroyed) throw AssertionError("viewer destroyed during cycle $cycle")
                    current.requestId != null &&
                        current.requestId != before.requestId &&
                        current.owner != before.owner &&
                        current.decoderPresent
                }
                val after = snapshot(scenario)
                Log.i(
                    TAG,
                    "cycle=$cycle oldRequest=${before.requestId} newRequest=${after.requestId} " +
                        "oldOwner=${before.owner} newOwner=${after.owner}",
                )
            }
        }

        val activity = requireNotNull(activityRef)
        waitUntil("final decoder release", 10_000L) {
            val current = snapshot(activity)
            current.destroyed && !current.decoderPresent
        }
        Log.i(TAG, "final decoder released")
        // Let the desktop capture registry finish before the next test requests
        // another session. This is test isolation, not a production retry timer.
        Thread.sleep(2_000L)
    }

    @Test
    fun normalStopReleasesDecoder() {
        val context = InstrumentationRegistry.getInstrumentation().targetContext
        RelayManager.start(context)
        waitUntil("relay connection", 20_000L) { RelayConnection.isConnected }
        val request = runBlocking {
            RelayManager.requestPeerScreen(
                context,
                ClusterPeer(id = "lilac-76eef038", name = "Lilac"),
            )
        }
        assertNotNull("desktop screen request was not created", request)
        requireNotNull(request)

        var activityRef: ScreenViewerActivity? = null
        ActivityScenario.launch<ScreenViewerActivity>(
            ScreenViewerActivity.intent(context, request),
        ).use { scenario ->
            scenario.onActivity { activityRef = it }
            waitUntil("initial decoder", 20_000L) {
                val current = snapshot(scenario)
                if (current.destroyed) throw AssertionError("viewer destroyed before initial decoder")
                current.decoderPresent
            }
        }

        val activity = requireNotNull(activityRef)
        waitUntil("normal Stop decoder release", 10_000L) {
            val current = snapshot(activity)
            current.destroyed && !current.decoderPresent
        }
        Log.i(TAG, "normal Stop decoder released")
        Thread.sleep(2_000L)
    }

    private fun recreateTexture(scenario: ActivityScenario<ScreenViewerActivity>) {
        scenario.onActivity { activity ->
            val texture = findTexture(activity.window.decorView)
                ?: throw AssertionError("viewer TextureView not found")
            val parent = texture.parent as? ViewGroup
                ?: throw AssertionError("TextureView has no parent")
            val index = parent.indexOfChild(texture)
            val layoutParams = texture.layoutParams
            parent.removeView(texture)
            parent.post {
                if (texture.parent == null) {
                    parent.addView(texture, index, layoutParams)
                }
            }
        }
    }

    private fun findTexture(view: View): TextureView? {
        if (view is TextureView) return view
        if (view !is ViewGroup) return null
        for (index in 0 until view.childCount) {
            findTexture(view.getChildAt(index))?.let { return it }
        }
        return null
    }

    private fun snapshot(scenario: ActivityScenario<ScreenViewerActivity>): Snapshot {
        if (scenario.state == Lifecycle.State.DESTROYED) {
            return Snapshot(requestId = null, owner = 0L, decoderPresent = false, destroyed = true)
        }
        var result: Snapshot? = null
        scenario.onActivity { result = snapshot(it) }
        return requireNotNull(result)
    }

    private fun snapshot(activity: ScreenViewerActivity): Snapshot {
        val state = readField(activity, "policyState")!!
        val request = readField(state, "request") as? ScreenShareRequest
        return Snapshot(
            requestId = request?.requestId,
            owner = readField(activity, "decoderOwner") as Long,
            decoderPresent = readField(activity, "decoder") != null,
            destroyed = (readField(activity, "destroyed") as AtomicBoolean).get(),
        )
    }

    private fun readField(target: Any, name: String): Any? {
        val field = target.javaClass.getDeclaredField(name)
        field.isAccessible = true
        return field.get(target)
    }

    private fun waitUntil(label: String, timeoutMs: Long, condition: () -> Boolean) {
        val deadline = SystemClock.uptimeMillis() + timeoutMs
        while (SystemClock.uptimeMillis() < deadline) {
            if (condition()) return
            Thread.sleep(50L)
        }
        fail("timed out waiting for $label")
    }

    companion object {
        private const val TAG = "ScreenLifecycleTest"
    }
}

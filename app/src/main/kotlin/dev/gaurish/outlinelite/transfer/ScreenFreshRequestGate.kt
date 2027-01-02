package dev.gaurish.outlinelite.transfer

import java.util.concurrent.atomic.AtomicLong

/**
 * Identifies the newest fresh-request/retry generation. Cancelling a coroutine
 * does not unsend its request, so an older result can still arrive after a
 * newer one. Activity checks this gate before dispatching those results.
 */
class ScreenFreshRequestGate {
    private val generation = AtomicLong(0L)

    /** Starts a new generation and returns its token. */
    fun next(): Long = generation.incrementAndGet()

    /** True only while [candidate] is still the newest generation. */
    fun isCurrent(candidate: Long): Boolean = generation.get() == candidate

    /** Invalidates every outstanding result and timer. */
    fun invalidate() {
        generation.incrementAndGet()
    }
}

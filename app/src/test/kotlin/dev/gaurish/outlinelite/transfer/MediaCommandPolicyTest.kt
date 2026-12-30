package dev.gaurish.outlinelite.transfer

import org.junit.Assert.assertEquals
import org.junit.Test

class MediaCommandPolicyTest {

    @Test
    fun authenticatedTimestampBoundariesMatchDesktop() {
        val now = 1_000_000L
        val cases = listOf(
            Triple("fresh command", now, true),
            Triple("command at the boundary", now - 30_000L, true),
            Triple("command past the window", now - 30_001L, false),
            Triple("mailbox replay", now - 60_000L, false),
            Triple("missing timestamp", 0L, false),
        )
        for ((name, authenticatedTs, want) in cases) {
            assertEquals(name, want, isMediaCommandFresh(authenticatedTs, now))
        }
    }
}

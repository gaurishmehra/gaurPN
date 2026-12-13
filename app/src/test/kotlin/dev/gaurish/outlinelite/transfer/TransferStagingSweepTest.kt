package dev.gaurish.outlinelite.transfer

import java.io.File
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class TransferStagingSweepTest {

    private val old = System.currentTimeMillis() - 8L * 24 * 60 * 60 * 1000
    private val fresh = System.currentTimeMillis() - 60_000L
    private val day = 24L * 60 * 60 * 1000

    private fun staging(dir: File, name: String, age: Long): File =
        File(dir, ".$name.tx-0123456789abcdef0123456789abcdef.part").apply {
            writeText("x")
            setLastModified(age)
        }

    @Test
    fun `deletes abandoned staging and keeps everything else`() {
        val dir = File.createTempFile("staging", "").let { it.delete(); it.mkdirs(); it }
        try {
            val abandoned = staging(dir, "movie.mkv", old)
            val inFlight = staging(dir, "now.mp4", fresh)
            // A user's own dotfile and a finished file must survive.
            val dotfile = File(dir, ".hidden").apply { writeText("mine"); setLastModified(old) }
            val normal = File(dir, "report.pdf").apply { writeText("x"); setLastModified(old) }
            // A stale file that only looks similar is not staging.
            val lookalike = File(dir, ".notes.tx-notahex.part").apply {
                writeText("x"); setLastModified(old)
            }

            val deleted = TransferStaging.sweepStale(dir, 7 * day)

            assertEquals("only the abandoned staging pair (part) is a candidate here", 1, deleted)
            assertFalse("abandoned .part must go", abandoned.exists())
            assertTrue("a transfer in progress must survive", inFlight.exists())
            assertTrue("a user dotfile must survive", dotfile.exists())
            assertTrue("an ordinary file must survive", normal.exists())
            assertTrue("a lookalike name must survive", lookalike.exists())
        } finally {
            dir.deleteRecursively()
        }
    }

    @Test
    fun `sweeps the state file too`() {
        val dir = File.createTempFile("staging", "").let { it.delete(); it.mkdirs(); it }
        try {
            val part = staging(dir, "big.iso", old)
            val state = File(dir, ".big.iso.tx-0123456789abcdef0123456789abcdef.state").apply {
                writeText("s"); setLastModified(old)
            }
            TransferStaging.sweepStale(dir, 7 * day)
            assertFalse(part.exists())
            assertFalse(state.exists())
        } finally {
            dir.deleteRecursively()
        }
    }

    @Test
    fun `a live transfer is never swept`() {
        val dir = File.createTempFile("staging", "").let { it.delete(); it.mkdirs(); it }
        try {
            val active = staging(dir, "inprogress.bin", System.currentTimeMillis())
            TransferStaging.sweepStale(dir, 7 * day)
            assertTrue("lastModified inside the window must be kept", active.exists())
        } finally {
            dir.deleteRecursively()
        }
    }

    @Test
    fun `a zero or negative window sweeps nothing`() {
        val dir = File.createTempFile("staging", "").let { it.delete(); it.mkdirs(); it }
        try {
            val abandoned = staging(dir, "gone.bin", old)
            assertEquals(0, TransferStaging.sweepStale(dir, 0))
            assertEquals(0, TransferStaging.sweepStale(dir, -1))
            assertTrue("a disabled window must not delete anything", abandoned.exists())
        } finally {
            dir.deleteRecursively()
        }
    }
}

private fun TransferStaging.sweepStale(dir: File, windowMs: Long) =
    sweepStale(dir, windowMs, System.currentTimeMillis())

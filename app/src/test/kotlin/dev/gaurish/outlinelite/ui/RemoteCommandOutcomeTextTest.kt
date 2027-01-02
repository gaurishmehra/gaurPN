package dev.gaurish.outlinelite.ui

import dev.gaurish.outlinelite.transfer.RemoteCommand
import org.junit.Assert.assertEquals
import org.junit.Test

class RemoteCommandOutcomeTextTest {
    private fun outcome(
        status: RemoteCommand.Status,
        output: String = "",
        exitCode: Int = 0,
    ) = RemoteCommand.Outcome(
        requestId = "req-0123456789abcdef",
        name = "lock",
        status = status,
        exitCode = exitCode,
        output = output,
        error = null,
    )

    @Test
    fun `real output is preserved and only trailing whitespace is removed`() {
        val text = commandOutcomeText(outcome(
            status = RemoteCommand.Status.OK,
            output = "first line\nsecond line\n\n",
        ))
        assertEquals("first line\nsecond line", text)
    }

    @Test
    fun `silent success has an explicit verdict`() {
        assertEquals(
            "lock completed successfully (exit 0); no output was returned.",
            commandOutcomeText(outcome(RemoteCommand.Status.OK)),
        )
    }

    @Test
    fun `silent failure includes its exit code`() {
        assertEquals(
            "lock failed (exit 7); no output was returned.",
            commandOutcomeText(outcome(RemoteCommand.Status.FAILED, exitCode = 7)),
        )
    }

    @Test
    fun `silent start failure does not claim exit zero`() {
        assertEquals(
            "lock failed; no output was returned.",
            commandOutcomeText(outcome(RemoteCommand.Status.FAILED)),
        )
    }

    @Test
    fun `silent timeout has an explicit verdict`() {
        assertEquals(
            "lock timed out; no output was returned.",
            commandOutcomeText(outcome(RemoteCommand.Status.TIMEOUT, exitCode = -1)),
        )
    }

    @Test
    fun `missing reply warns that the desktop may still have run the command`() {
        val message = commandNoReplyMessage("Lilac", "unlock")
        assertEquals(
            "No reply from Lilac. The link may be down or the phone timed out. " +
                "The desktop may still have run \"unlock\"; check it before retrying.",
            message,
        )
    }
}

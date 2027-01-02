package dev.gaurish.outlinelite.ui

import dev.gaurish.outlinelite.transfer.RemoteCommand

internal fun commandNoReplyMessage(peerName: String, commandName: String): String =
    "No reply from $peerName. The link may be down or the phone timed out. " +
        "The desktop may still have run \"$commandName\"; check it before retrying."

/** Real command output wins; older desktops still get a useful silent-result message. */
internal fun commandOutcomeText(outcome: RemoteCommand.Outcome): String {
    if (outcome.output.isNotBlank()) return outcome.output.trimEnd()
    val name = outcome.name ?: "Command"
    return when (outcome.status) {
        RemoteCommand.Status.OK ->
            "$name completed successfully (exit ${outcome.exitCode}); no output was returned."
        RemoteCommand.Status.FAILED -> {
            val exit = if (outcome.exitCode == 0) "" else " (exit ${outcome.exitCode})"
            "$name failed$exit; no output was returned."
        }
        RemoteCommand.Status.TIMEOUT -> "$name timed out; no output was returned."
        else -> ""
    }
}

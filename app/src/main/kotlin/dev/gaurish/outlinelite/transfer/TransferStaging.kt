package dev.gaurish.outlinelite.transfer

import java.io.File

/**
 * Hidden staging paths for an inbound transfer.
 *
 * Every receive path (v1 pipe, v2 chunks, v3 sealed offer) builds its
 * `.part`/`.state` names here. The transfer id is peer-supplied, so the shape
 * check plus the canonical-path check are the traversal guard: a crafted id
 * such as `../../evil` must never steer a write outside Downloads. Pure JVM
 * so the guard is unit-testable without Android.
 */
internal object TransferStaging {

    data class Files(val part: File, val state: File)

    /**
     * Returns the staging pair for [transferId], or null when the id is not
     * `tx-<32 lowercase hex>` or either path resolves outside [downloadsDir].
     */
    fun forTransfer(downloadsDir: File, cleanName: String, transferId: String): Files? {
        if (!Crypto.isTransferId(transferId)) return null
        val part = File(downloadsDir, ".$cleanName.$transferId.part")
        val state = File(downloadsDir, ".$cleanName.$transferId.state")
        if (!Crypto.isPathInsideDirectory(part, downloadsDir)) return null
        if (!Crypto.isPathInsideDirectory(state, downloadsDir)) return null
        return Files(part, state)
    }

    /** The exact shape [forTransfer] produces: `.<name>.tx-<32 hex>.part|state`. */
    private val STAGING_SHAPE = Regex(""".*\btx-[0-9a-f]{32}\.(part|state)$""")

    /** How many directory entries one sweep will look at. */
    const val SWEEP_LIMIT = 512

    /**
     * Deletes staging leftovers from transfers nobody is coming back to.
     *
     * A receive that fails or is cancelled keeps its `.part` and `.state` on
     * purpose, so the sender's retry resumes instead of starting over. Nothing
     * removes them once the sender gives up, so an abandoned transfer leaves its
     * bytes in Downloads permanently: a 2 GiB transfer means 2 GiB of hidden
     * files the user cannot see and will not think to delete. Found in the wild:
     * a 5 MiB `.part` and its `.state` from two weeks earlier.
     *
     * Only names matching the exact staging shape are candidates, so a user's own
     * dotfile is never touched. The cutoff is measured from lastModified, which a
     * live transfer's writes keep pushing forward, so a transfer in progress
     * cannot be swept even if it started days ago.
     *
     * Returns how many files were deleted. Best-effort: a failure to delete is
     * not an error worth propagating.
     */
    fun sweepStale(
        downloadsDir: File,
        maxAgeMs: Long,
        now: Long = System.currentTimeMillis(),
        limit: Int = SWEEP_LIMIT,
    ): Int {
        if (maxAgeMs <= 0) return 0
        val entries = downloadsDir.listFiles() ?: return 0
        val cutoff = now - maxAgeMs
        var deleted = 0
        var inspected = 0
        for (entry in entries) {
            if (inspected >= limit) break
            if (!entry.isFile) continue
            val name = entry.name
            if (!name.startsWith(".")) continue
            if (!STAGING_SHAPE.matches(name)) continue
            inspected++
            if (entry.lastModified() >= cutoff) continue
            if (entry.delete()) deleted++
        }
        return deleted
    }
}

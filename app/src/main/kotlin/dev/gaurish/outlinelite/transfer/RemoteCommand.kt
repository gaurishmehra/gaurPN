package dev.gaurish.outlinelite.transfer

import org.json.JSONArray
import org.json.JSONObject

/**
 * The wire shape of a `command` request and its `command_result` reply.
 *
 * The desktop is the target: it owns an allowlist of programs it is willing to
 * run, and the phone asks by name. Nothing here carries a shell string — the
 * phone sends a name, the desktop resolves it against its own file, and a name
 * it does not know is answered `unknown`. The reply is display text plus an
 * exit code, capped so a chatty script cannot grow an envelope past what the
 * relay will carry.
 *
 * Pure Kotlin — no Android imports — and strict in both directions, so the
 * parsing rules are JVM unit-testable.
 */
internal object RemoteCommand {

    /** Wire values of the reply status. */
    enum class Status(val wire: String) {
        OK("ok"),
        DENIED("denied"),
        UNKNOWN("unknown"),
        UNSUPPORTED("unsupported"),
        RATE_LIMITED("rate_limited"),
        TIMEOUT("timeout"),
        FAILED("failed"),
        ;

        companion object {
            fun fromWire(value: String): Status? = entries.firstOrNull { it.wire == value }
        }
    }

    /** One entry of the desktop's allowlist, as advertised to the phone. */
    internal data class Entry(
        val name: String,
        val description: String?,
        val acceptsArgs: Boolean,
    )

    /** The desktop's allowlist, as returned by a `list` request. */
    internal data class Catalog(
        val requestId: String,
        val commands: List<Entry>,
    )

    /** What came back from a `run` request. */
    internal data class Outcome(
        val requestId: String,
        val name: String?,
        val status: Status,
        val exitCode: Int,
        val output: String,
        val error: String?,
    )

    const val MAX_COMMANDS = 64
    const val MAX_NAME_CHARS = 32
    const val MAX_DESCRIPTION_CHARS = 120
    const val MAX_OUTPUT_CHARS = 8 * 1024

    private const val MAX_ERROR_CHARS = 240

    /** Op field values; one kind covers both operations. */
    const val OP_LIST = "list"
    const val OP_RUN = "run"

    private val NAME_PATTERN = Regex("^[a-z0-9][a-z0-9._-]{0,31}$")

    /** A command name is lowercase, short, and free of anything escapable. */
    fun isCommandName(value: String): Boolean = NAME_PATTERN.matches(value)

    /**
     * Builds a request, either for the catalogue ([OP_LIST]) or for one run
     * ([OP_RUN]). The routing fields mirror browse and fetch: the reply is
     * addressed to [requesterId], and [originId] carries the device the user
     * was actually driving when this phone relays for another.
     */
    fun buildRequest(
        requestId: String,
        requesterId: String,
        originId: String?,
        requesterName: String,
        targetId: String,
        op: String,
        ts: Long,
        name: String? = null,
        args: List<String>? = null,
    ): JSONObject = JSONObject().apply {
        put("request_id", requestId)
        put("requester_id", requesterId)
        if (!originId.isNullOrEmpty()) put("origin_id", originId)
        put("requester_name", requesterName)
        put("target_id", targetId)
        put("op", op)
        if (name != null) put("name", name)
        if (!args.isNullOrEmpty()) put("args", JSONArray(args))
        put("ts", ts)
    }

    /**
     * Parses a `command_result`.
     *
     * The envelope is strict: a bad request id, an unknown status, or a
     * timestamp that is not positive rejects the whole payload. Individual
     * catalogue rows are not — one malformed entry is skipped so a single bad
     * name on the desktop cannot blank the list.
     */
    fun parseResult(json: JSONObject): Any? {
        val requestId = json.optString("request_id")
        if (!RequestCodec.isRequestId(requestId)) return null
        val op = json.optString("op")
        val status = Status.fromWire(json.optString("status")) ?: return null
        if (positiveLong(json, "ts") == null) return null

        return when (op) {
            OP_LIST -> {
                val raw = json.opt("commands")
                if (status != Status.OK) {
                    // A refusal has no catalogue; anything else is malformed.
                    if (raw != null && raw != JSONObject.NULL) return null
                    Catalog(requestId, emptyList())
                } else {
                    val array = raw as? JSONArray ?: return null
                    Catalog(requestId, parseEntries(array))
                }
            }

            OP_RUN -> {
                val exitCode = when (val raw = json.opt("exit_code")) {
                    null, JSONObject.NULL -> 0
                    is Number -> raw.toInt()
                    else -> return null
                }
                val output = when (val raw = json.opt("output")) {
                    null, JSONObject.NULL -> ""
                    is String -> raw.take(MAX_OUTPUT_CHARS)
                    else -> return null
                }
                val name = when (val raw = json.opt("name")) {
                    null, JSONObject.NULL -> null
                    is String -> if (isCommandName(raw)) raw else null
                    else -> return null
                }
                Outcome(
                    requestId = requestId,
                    name = name,
                    status = status,
                    exitCode = exitCode,
                    output = output,
                    error = optionalString(json, "error", MAX_ERROR_CHARS),
                )
            }

            else -> null
        }
    }

    /**
     * Typed views over [parseResult]. A caller always knows which reply it
     * asked for, so the alternative is a cast at every call site.
     */
    fun parseCatalog(json: JSONObject): Catalog? = parseResult(json) as? Catalog

    fun parseOutcome(json: JSONObject): Outcome? = parseResult(json) as? Outcome

    private fun parseEntries(array: JSONArray): List<Entry> {        val out = ArrayList<Entry>(minOf(array.length(), MAX_COMMANDS))
        val seen = HashSet<String>(minOf(array.length(), MAX_COMMANDS) * 2)
        for (index in 0 until array.length()) {
            if (out.size >= MAX_COMMANDS) break
            val row = array.optJSONObject(index) ?: continue
            val name = row.opt("name") as? String ?: continue
            if (!isCommandName(name)) continue
            if (!seen.add(name)) continue
            val description = (row.opt("description") as? String)
                ?.trim()
                ?.take(MAX_DESCRIPTION_CHARS)
                ?.ifBlank { null }
            val acceptsArgs = row.opt("accepts_args") == true
            out.add(Entry(name, description, acceptsArgs))
        }
        return out
    }

    private fun positiveLong(json: JSONObject, key: String): Long? {
        val raw = json.opt(key)
        val value = when (raw) {
            is Number -> raw.toDouble()
            else -> return null
        }
        // JSON has no integer type: reject anything that is not a plain,
        // exactly representable positive count.
        if (value <= 0.0) return null
        if (value != Math.floor(value)) return null
        if (value > 9_007_199_254_740_991.0) return null
        return value.toLong()
    }

    private fun optionalString(json: JSONObject, key: String, max: Int): String? =
        when (val raw = json.opt(key)) {
            null, JSONObject.NULL -> null
            is String -> raw.trim().take(max).ifBlank { null }
            else -> null
        }
}

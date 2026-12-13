package dev.gaurish.outlinelite.transfer

import org.json.JSONArray
import org.json.JSONObject
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class RemoteCommandTest {

    private val requestId = "req-0123456789abcdef"

    private fun result(body: JSONObject.() -> Unit): JSONObject = JSONObject().apply {
        put("request_id", requestId)
        put("ts", 1_700_000_000_000L)
        body()
    }

    // ------------------------------------------------------------ name shape

    @Test
    fun `command names are lowercase and escapable only in the allowed set`() {
        assertTrue(RemoteCommand.isCommandName("lock"))
        assertTrue(RemoteCommand.isCommandName("night-backup"))
        assertTrue(RemoteCommand.isCommandName("audio.mute"))
        assertTrue(RemoteCommand.isCommandName("v2_start"))
        assertFalse(RemoteCommand.isCommandName("Lock"))
        assertFalse(RemoteCommand.isCommandName("lock screen"))
        assertFalse(RemoteCommand.isCommandName("../etc/passwd"))
        assertFalse(RemoteCommand.isCommandName("-rf"))
        assertFalse(RemoteCommand.isCommandName(""))
        assertFalse(RemoteCommand.isCommandName("a".repeat(RemoteCommand.MAX_NAME_CHARS + 1)))
    }

    // ----------------------------------------------------------- buildRequest

    @Test
    fun `list request carries routing fields and no name`() {
        val built = RemoteCommand.buildRequest(
            requestId = requestId,
            requesterId = "pixel",
            originId = null,
            requesterName = "Pixel",
            targetId = "laptop",
            op = RemoteCommand.OP_LIST,
            ts = 42L,
        )
        assertEquals(requestId, built.getString("request_id"))
        assertEquals("pixel", built.getString("requester_id"))
        assertEquals("laptop", built.getString("target_id"))
        assertEquals(RemoteCommand.OP_LIST, built.getString("op"))
        assertEquals(42L, built.getLong("ts"))
        assertFalse(built.has("name"))
        assertFalse(built.has("origin_id"))
    }

    @Test
    fun `run request carries the name and separate args`() {
        val built = RemoteCommand.buildRequest(
            requestId = requestId,
            requesterId = "pixel",
            originId = "tablet",
            requesterName = "Pixel",
            targetId = "laptop",
            op = RemoteCommand.OP_RUN,
            ts = 7L,
            name = "night-backup",
            args = listOf("--dry-run", "a b"),
        )
        assertEquals("night-backup", built.getString("name"))
        val args = built.getJSONArray("args")
        assertEquals(2, args.length())
        assertEquals("--dry-run", args.getString(0))
        assertEquals("a b", args.getString(1))
        assertEquals("tablet", built.getString("origin_id"))
    }

    // ------------------------------------------------------------- parseResult

    @Test
    fun `catalogue rows parse and keep file order`() {
        val parsed = RemoteCommand.parseResult(
            result {
                put("op", RemoteCommand.OP_LIST)
                put("status", "ok")
                put(
                    "commands",
                    JSONArray()
                        .put(JSONObject().put("name", "zeta"))
                        .put(
                            JSONObject()
                                .put("name", "alpha")
                                .put("description", "  Reboot the desktop  ")
                                .put("accepts_args", true),
                        ),
                )
            },
        ) as RemoteCommand.Catalog
        assertEquals(requestId, parsed.requestId)
        assertEquals(2, parsed.commands.size)
        assertEquals("zeta", parsed.commands[0].name)
        assertNull(parsed.commands[0].description)
        assertEquals("alpha", parsed.commands[1].name)
        assertEquals("Reboot the desktop", parsed.commands[1].description)
        assertTrue(parsed.commands[1].acceptsArgs)
    }

    @Test
    fun `one malformed catalogue row does not blank the list`() {
        val parsed = RemoteCommand.parseResult(
            result {
                put("op", RemoteCommand.OP_LIST)
                put("status", "ok")
                put(
                    "commands",
                    JSONArray()
                        .put(JSONObject().put("name", "ok-one"))
                        .put(JSONObject().put("name", "BAD NAME"))
                        .put(JSONObject().put("name", 17))
                        .put(JSONObject().put("description", "no name"))
                        .put(JSONObject().put("name", "ok-one")),
                )
            },
        ) as RemoteCommand.Catalog
        assertEquals(listOf("ok-one"), parsed.commands.map { it.name })
    }

    @Test
    fun `catalogue is capped`() {
        val array = JSONArray()
        repeat(RemoteCommand.MAX_COMMANDS + 20) { index ->
            array.put(JSONObject().put("name", "cmd$index"))
        }
        val parsed = RemoteCommand.parseResult(
            result {
                put("op", RemoteCommand.OP_LIST)
                put("status", "ok")
                put("commands", array)
            },
        ) as RemoteCommand.Catalog
        assertEquals(RemoteCommand.MAX_COMMANDS, parsed.commands.size)
    }

    @Test
    fun `a refused catalogue carries no entries`() {
        val parsed = RemoteCommand.parseResult(
            result {
                put("op", RemoteCommand.OP_LIST)
                put("status", "denied")
            },
        ) as RemoteCommand.Catalog
        assertTrue(parsed.commands.isEmpty())
    }

    @Test
    fun `run outcome carries exit code and bounded output`() {
        val long = "x".repeat(RemoteCommand.MAX_OUTPUT_CHARS + 500)
        val parsed = RemoteCommand.parseResult(
            result {
                put("op", RemoteCommand.OP_RUN)
                put("status", "failed")
                put("name", "night-backup")
                put("exit_code", 3)
                put("output", long)
                put("error", "  backup target missing  ")
            },
        ) as RemoteCommand.Outcome
        assertEquals(RemoteCommand.Status.FAILED, parsed.status)
        assertEquals("night-backup", parsed.name)
        assertEquals(3, parsed.exitCode)
        assertEquals(RemoteCommand.MAX_OUTPUT_CHARS, parsed.output.length)
        assertEquals("backup target missing", parsed.error)
    }

    @Test
    fun `timeout is its own status`() {
        val parsed = RemoteCommand.parseResult(
            result {
                put("op", RemoteCommand.OP_RUN)
                put("status", "timeout")
                put("name", "slow")
                put("exit_code", -1)
                put("output", "")
            },
        ) as RemoteCommand.Outcome
        assertEquals(RemoteCommand.Status.TIMEOUT, parsed.status)
        assertEquals(-1, parsed.exitCode)
    }

    @Test
    fun `unknown status rejects the payload`() {
        assertNull(
            RemoteCommand.parseResult(
                result {
                    put("op", RemoteCommand.OP_RUN)
                    put("status", "probably_fine")
                },
            ),
        )
    }

    @Test
    fun `unknown op rejects the payload`() {
        assertNull(
            RemoteCommand.parseResult(
                result {
                    put("op", "delete_everything")
                    put("status", "ok")
                },
            ),
        )
    }

    @Test
    fun `bad request id and timestamp reject the payload`() {
        assertNull(
            RemoteCommand.parseResult(
                JSONObject()
                    .put("request_id", "not-a-request")
                    .put("op", RemoteCommand.OP_RUN)
                    .put("status", "ok")
                    .put("ts", 1L),
            ),
        )
        assertNull(
            RemoteCommand.parseResult(
                JSONObject()
                    .put("request_id", requestId)
                    .put("op", RemoteCommand.OP_RUN)
                    .put("status", "ok")
                    .put("ts", 0L),
            ),
        )
    }

    @Test
    fun `a fractional timestamp is rejected`() {
        assertNull(
            RemoteCommand.parseResult(
                JSONObject()
                    .put("request_id", requestId)
                    .put("op", RemoteCommand.OP_RUN)
                    .put("status", "ok")
                    .put("ts", 1.5),
            ),
        )
    }

    @Test
    fun `a list reply with a non-array catalogue is rejected`() {
        assertNull(
            RemoteCommand.parseResult(
                result {
                    put("op", RemoteCommand.OP_LIST)
                    put("status", "ok")
                    put("commands", "lock, reboot")
                },
            ),
        )
    }

    @Test
    fun `a run reply with a non-numeric exit code is rejected`() {
        assertNull(
            RemoteCommand.parseResult(
                result {
                    put("op", RemoteCommand.OP_RUN)
                    put("status", "ok")
                    put("exit_code", "zero")
                },
            ),
        )
    }
}

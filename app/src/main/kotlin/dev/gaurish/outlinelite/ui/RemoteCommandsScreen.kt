package dev.gaurish.outlinelite.ui

import androidx.activity.compose.BackHandler
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.animation.AnimatedContent
import androidx.compose.animation.core.tween
import androidx.compose.animation.fadeIn
import androidx.compose.animation.fadeOut
import androidx.compose.animation.togetherWith
import androidx.compose.foundation.background
import androidx.compose.foundation.border
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.navigationBarsPadding
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.statusBarsPadding
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.selection.SelectionContainer
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.painterResource
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import dev.gaurish.outlinelite.R
import dev.gaurish.outlinelite.ScreenViewerActivity
import dev.gaurish.outlinelite.transfer.ClusterPeer
import dev.gaurish.outlinelite.transfer.RelayManager
import dev.gaurish.outlinelite.transfer.RemoteCommand
import kotlinx.coroutines.launch

/**
 * Runs an allowlisted command on a peer desktop.
 *
 * The phone never names a program: it asks the desktop for the list it is
 * willing to run and then asks for one of those by name. That is why this
 * screen has no free-text field and no argument editor. A desktop that has not
 * been updated, or has no allowlist, answers with an empty list and the screen
 * says so instead of offering a control that would fail.
 */
@Composable
fun RemoteCommandsScreen(
    peer: ClusterPeer,
    onBack: () -> Unit,
) {
    val context = LocalContext.current
    val scope = rememberCoroutineScope()
    val scheme = MaterialTheme.colorScheme

    var catalog by remember(peer.id) { mutableStateOf<RemoteCommand.Catalog?>(null) }
    var loading by remember(peer.id) { mutableStateOf(true) }
    var running by remember(peer.id) { mutableStateOf<String?>(null) }
    var outcome by remember(peer.id) { mutableStateOf<RemoteCommand.Outcome?>(null) }
    var commandNote by remember(peer.id) { mutableStateOf<String?>(null) }
    var shotNote by remember(peer.id) { mutableStateOf<String?>(null) }
    var shotBusy by remember(peer.id) { mutableStateOf(false) }
    var screenNote by remember(peer.id) { mutableStateOf<String?>(null) }
    var screenBusy by remember(peer.id) { mutableStateOf(false) }
    val screenLauncher = rememberLauncherForActivityResult(
        ActivityResultContracts.StartActivityForResult(),
    ) {
        screenBusy = false
    }

    BackHandler { onBack() }

    LaunchedEffect(peer.id) {
        loading = true
        catalog = RelayManager.requestCommandCatalog(context, peer)
        loading = false
    }

    val run: (String) -> Unit = { name ->
        if (running == null) {
            scope.launch {
                running = name
                outcome = null
                commandNote = null
                val result = RelayManager.runRemoteCommand(context, peer, name)
                outcome = result
                if (result == null) {
                    commandNote = commandNoReplyMessage(peer.name, name)
                }
                running = null
            }
        }
    }

    Scaffold(
        containerColor = scheme.background,
        topBar = {
            Column(
                Modifier
                    .fillMaxWidth()
                    .background(scheme.surface)
                    .statusBarsPadding(),
            ) {
                Row(
                    modifier = Modifier
                        .fillMaxWidth()
                        .heightIn(min = 56.dp)
                        .padding(start = 4.dp, end = 12.dp),
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    IconButton(
                        onClick = onBack,
                        modifier = Modifier.semantics {
                            contentDescription = "Back"
                        },
                    ) {
                        Icon(
                            painter = painterResource(R.drawable.ic_back),
                            contentDescription = null,
                            tint = scheme.onSurfaceVariant,
                        )
                    }
                    Spacer(Modifier.width(4.dp))
                    Column(Modifier.weight(1f)) {
                        Text(
                            "Desktop",
                            style = BenchType.Title,
                            color = scheme.onSurface,
                        )
                        Text(
                            peer.name,
                            style = BenchType.Caption,
                            color = scheme.onSurfaceVariant,
                            maxLines = 1,
                            overflow = TextOverflow.Ellipsis,
                        )
                    }
                    if (!loading) {
                        TextButton(
                            onClick = {
                                scope.launch {
                                    loading = true
                                    outcome = null
                                    commandNote = null
                                    catalog = RelayManager.requestCommandCatalog(context, peer)
                                    loading = false
                                }
                            },
                            modifier = Modifier.heightIn(min = 48.dp),
                        ) {
                            Text("Refresh", style = BenchType.Caption)
                        }
                    }
                }
                BenchDivider()
            }
        },
    ) { padding ->
        Column(
            Modifier
                .fillMaxSize()
                .padding(padding)
                .navigationBarsPadding(),
        ) {
            // These actions sit above the command list because they are
            // peer-media operations, not allowlisted commands.
            PeerScreenActionRow(
                title = "Take a screenshot",
                description = "Capture ${peer.name}'s screen and send it here.",
                busy = shotBusy,
                note = shotNote,
                actionLabel = "Ask",
                onClick = {
                    if (!shotBusy) {
                        scope.launch {
                            shotBusy = true
                            shotNote = null
                            val requestId = RelayManager.requestPeerScreenshot(context, peer)
                            shotNote = if (requestId == null) {
                                "Could not ask. The link is down."
                            } else {
                                "Asked ${peer.name}. The picture arrives as a file."
                            }
                            shotBusy = false
                        }
                    }
                },
            )
            PeerScreenActionRow(
                title = "Watch live screen",
                description = "Watch ${peer.name}'s desktop live here.",
                busy = screenBusy,
                note = screenNote,
                actionLabel = "Watch",
                onClick = {
                    if (!screenBusy) {
                        scope.launch {
                            screenBusy = true
                            screenNote = null
                            val request = RelayManager.requestPeerScreen(context, peer)
                            if (request == null) {
                                screenNote = "Could not ask. The link is down."
                                screenBusy = false
                            } else {
                                screenNote = "Asked ${peer.name}. Allow the prompt there to start live view."
                                screenLauncher.launch(ScreenViewerActivity.intent(context, request))
                            }
                        }
                    }
                },
            )
            BenchDivider()
            BenchSectionHeader("Commands")
            commandNote?.let { note ->
                CommandLocalNotice(
                    message = note,
                    onDismiss = { commandNote = null },
                )
            }
            outcome?.let { result ->
                CommandOutcomePanel(
                    peerName = peer.name,
                    outcome = result,
                    onDismiss = { outcome = null },
                )
            }

            AnimatedContent(
                targetState = loading to catalog,
                transitionSpec = {
                    fadeIn(tween(Motion.Base)).togetherWith(fadeOut(tween(Motion.Quick)))
                },
                label = "commands_state",
            ) { (isLoading, current) ->
                when {
                    isLoading -> CommandNotice(
                        title = "Asking " + peer.name,
                        body = "Waiting for the list of commands this desktop allows.",
                        busy = true,
                    )

                    current == null -> CommandNotice(
                        title = "No answer",
                        body = "The desktop did not reply. It may be offline, " +
                            "running an older build, or no longer trusted.",
                        busy = false,
                    )

                    current.commands.isEmpty() -> CommandNotice(
                        title = "No commands configured",
                        body = "Add entries to ~/.config/gaur-share/commands.json " +
                            "on " + peer.name + ", then refresh.",
                        busy = false,
                    )

                    else -> LazyColumn(Modifier.fillMaxSize()) {
                        items(current.commands, key = { it.name }) { entry ->
                            CommandRow(
                                entry = entry,
                                busy = running == entry.name,
                                enabled = running == null,
                                onClick = { run(entry.name) },
                            )
                            BenchDivider(inset = 16.dp)
                        }
                    }
                }
            }
        }
    }
}

@Composable
private fun CommandRow(
    entry: RemoteCommand.Entry,
    busy: Boolean,
    enabled: Boolean,
    onClick: () -> Unit,
) {
    val scheme = MaterialTheme.colorScheme
    Row(
        modifier = Modifier
            .fillMaxWidth()
            .clickable(enabled = enabled, onClick = onClick)
            .heightIn(min = 64.dp)
            .padding(horizontal = 16.dp, vertical = 12.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Column(Modifier.weight(1f)) {
            Text(
                entry.name,
                style = BenchType.Data,
                color = if (enabled) scheme.onSurface else scheme.onSurfaceVariant,
                maxLines = 1,
                overflow = TextOverflow.Ellipsis,
            )
            entry.description?.let { description ->
                Spacer(Modifier.height(2.dp))
                Text(
                    description,
                    style = BenchType.Caption,
                    color = scheme.onSurfaceVariant,
                    maxLines = 2,
                    overflow = TextOverflow.Ellipsis,
                )
            }
            if (entry.acceptsArgs) {
                Spacer(Modifier.height(2.dp))
                Text(
                    "accepts arguments",
                    style = BenchType.Label,
                    color = scheme.onSurfaceVariant,
                )
            }
        }
        Spacer(Modifier.width(12.dp))
        if (busy) {
            CircularProgressIndicator(
                modifier = Modifier.size(18.dp),
                strokeWidth = 2.dp,
                color = scheme.primary,
            )
        } else {
            Text(
                "Run",
                style = BenchType.Label,
                color = if (enabled) scheme.primary else scheme.onSurfaceVariant,
            )
        }
    }
}

@Composable
private fun CommandNotice(
    title: String,
    body: String,
    busy: Boolean,
) {
    val scheme = MaterialTheme.colorScheme
    Column(
        modifier = Modifier
            .fillMaxWidth()
            .padding(horizontal = 24.dp, vertical = 40.dp),
        horizontalAlignment = Alignment.CenterHorizontally,
        verticalArrangement = Arrangement.spacedBy(10.dp),
    ) {
        if (busy) {
            CircularProgressIndicator(
                modifier = Modifier.size(22.dp),
                strokeWidth = 2.dp,
                color = scheme.primary,
            )
        }
        Text(
            title,
            style = BenchType.Section,
            color = scheme.onSurface,
        )
        Text(
            body,
            style = BenchType.Body,
            color = scheme.onSurfaceVariant,
        )
    }
}

@Composable
private fun CommandLocalNotice(
    message: String,
    onDismiss: () -> Unit,
) {
    val scheme = MaterialTheme.colorScheme
    Column(
        modifier = Modifier
            .fillMaxWidth()
            .padding(horizontal = 16.dp, vertical = 12.dp)
            .clip(RoundedCornerShape(12.dp))
            .background(scheme.surfaceContainerHigh)
            .border(1.dp, scheme.outlineVariant, RoundedCornerShape(12.dp))
            .padding(14.dp),
        verticalArrangement = Arrangement.spacedBy(8.dp),
    ) {
        Row(verticalAlignment = Alignment.CenterVertically) {
            Column(Modifier.weight(1f)) {
                Text("No command reply", style = BenchType.Data, color = scheme.onSurface)
                Text(message, style = BenchType.Caption, color = scheme.error)
            }
            TextButton(
                onClick = onDismiss,
                modifier = Modifier.heightIn(min = 48.dp),
            ) {
                Text("Dismiss", style = BenchType.Caption)
            }
        }
    }
}

/**
 * The result of one run. Output is selectable because the interesting case is
 * a script that printed an error the user wants to copy somewhere.
 */
@Composable
private fun CommandOutcomePanel(
    peerName: String,
    outcome: RemoteCommand.Outcome,
    onDismiss: () -> Unit,
) {
    val scheme = MaterialTheme.colorScheme
    val (label, tint) = when (outcome.status) {
        RemoteCommand.Status.OK -> "Ran on " + peerName to scheme.primary
        RemoteCommand.Status.DENIED -> "Not trusted" to scheme.error
        RemoteCommand.Status.UNKNOWN -> "Unknown command" to scheme.error
        RemoteCommand.Status.UNSUPPORTED -> "Not supported" to scheme.onSurfaceVariant
        RemoteCommand.Status.RATE_LIMITED -> "Slow down" to scheme.error
        RemoteCommand.Status.TIMEOUT -> "Timed out" to scheme.error
        RemoteCommand.Status.FAILED -> "Exited " + outcome.exitCode to scheme.error
    }
    val outputText = commandOutcomeText(outcome)
    Column(
        modifier = Modifier
            .fillMaxWidth()
            .padding(horizontal = 16.dp, vertical = 12.dp)
            .clip(RoundedCornerShape(12.dp))
            .background(scheme.surfaceContainerHigh)
            .border(1.dp, scheme.outlineVariant, RoundedCornerShape(12.dp))
            .padding(14.dp),
        verticalArrangement = Arrangement.spacedBy(8.dp),
    ) {
        Row(verticalAlignment = Alignment.CenterVertically) {
            Column(Modifier.weight(1f)) {
                Text(
                    outcome.name ?: "Command",
                    style = BenchType.Data,
                    color = scheme.onSurface,
                )
                Text(label, style = BenchType.Caption, color = tint)
            }
            TextButton(
                onClick = onDismiss,
                modifier = Modifier.heightIn(min = 48.dp),
            ) {
                Text("Dismiss", style = BenchType.Caption)
            }
        }
        outcome.error?.let { error ->
            Text(error, style = BenchType.Caption, color = scheme.error)
        }
        if (outputText.isNotBlank()) {
            Box(
                modifier = Modifier
                    .fillMaxWidth()
                    .heightIn(max = 220.dp)
                    .verticalScroll(rememberScrollState()),
            ) {
                SelectionContainer {
                    Text(
                        outputText,
                        style = BenchType.Data.copy(fontSize = 12.sp, fontWeight = FontWeight.Normal),
                        color = scheme.onSurfaceVariant,
                    )
                }
            }
        }
    }
}

@Composable
private fun PeerScreenActionRow(
    title: String,
    description: String,
    busy: Boolean,
    note: String?,
    actionLabel: String,
    onClick: () -> Unit,
) {
    val scheme = MaterialTheme.colorScheme
    Row(
        modifier = Modifier
            .fillMaxWidth()
            .clickable(enabled = !busy, onClick = onClick)
            .heightIn(min = 64.dp)
            .padding(horizontal = 16.dp, vertical = 12.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Column(Modifier.weight(1f)) {
            Text(
                title,
                style = BenchType.Section,
                color = if (busy) scheme.onSurfaceVariant else scheme.onSurface,
            )
            Spacer(Modifier.height(2.dp))
            Text(
                note ?: description,
                style = BenchType.Caption,
                color = scheme.onSurfaceVariant,
            )
        }
        Spacer(Modifier.width(12.dp))
        if (busy) {
            CircularProgressIndicator(
                modifier = Modifier.size(18.dp),
                strokeWidth = 2.dp,
                color = scheme.primary,
            )
        } else {
            Text(actionLabel, style = BenchType.Label, color = scheme.primary)
        }
    }
}

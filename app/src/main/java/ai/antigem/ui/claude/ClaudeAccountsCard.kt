package ai.antigem.ui.claude

import ai.antigem.data.agent.claude.ClaudeAccount
import ai.antigem.data.agent.claude.ClaudeAccountManager
import ai.antigem.data.agent.claude.sameSignInAs
import ai.antigem.i18n.L
import ai.antigem.ui.settings.SettingsSection
import ai.antigem.ui.settings.components.SettingsActions
import ai.antigem.ui.settings.search.searchableSetting
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.outlined.Delete
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.semantics.clearAndSetSemantics
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.heading
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp

/**
 * Settings > Claude Code > Account & CLI, under the account card (and in the profile sheet): several Claude accounts,
 * each with its own sign-in, settings and chats, and which one new chats use. Nothing here on a bridge without accounts.
 */
@Composable
fun ClaudeAccountsCard(manager: ClaudeAccountManager, modifier: Modifier = Modifier) {
    val accounts by manager.accounts.collectAsState()
    val status by manager.status.collectAsState()
    val busy by manager.isBusy.collectAsState()
    var adding by remember { mutableStateOf(false) }
    var signingIn by remember { mutableStateOf(false) }
    var deleting by remember { mutableStateOf<ClaudeAccount?>(null) }
    val subtle = MaterialTheme.colorScheme.onSurface.copy(alpha = 0.6f)
    if (accounts.isEmpty()) return

    Surface(
        shape = RoundedCornerShape(16.dp),
        color = ai.antigem.ui.settings.components.settingsCardColor(),
        modifier = modifier.searchableSetting(
            SettingsSection.CLAUDE_PAGE, L.claude.accountsCard.claudeAccounts,
            keywords = "multiple accounts switch add second profile work personal", page = "ACCOUNT"
        ).fillMaxWidth()
    ) {
        Column(Modifier.padding(14.dp)) {
            Text(L.claude.accountsCard.claudeAccounts, fontWeight = FontWeight.Bold, fontSize = 14.sp, modifier = Modifier.semantics { heading() })
            Spacer(Modifier.height(6.dp))
            Text(L.claude.accountsCard.intro, fontSize = 12.sp, color = subtle)
            accounts.forEach { acc ->
                // the CLI's own answer for the active account; for the others what their files say
                val signedIn = status?.auth?.loggedIn?.takeIf { acc.active } ?: acc.signed_in
                Spacer(Modifier.height(8.dp))
                SettingsActions(Modifier.fillMaxWidth(), Arrangement.SpaceBetween) {
                    Row(Modifier.semantics(mergeDescendants = true) {}, verticalAlignment = Alignment.CenterVertically) {
                        Surface(shape = CircleShape, color = MaterialTheme.colorScheme.primary.copy(alpha = 0.15f), modifier = Modifier.size(30.dp).clearAndSetSemantics { }) {
                            Box(contentAlignment = Alignment.Center) {
                                Text(acc.label.take(1).uppercase(), fontWeight = FontWeight.Bold, fontSize = 13.sp, color = MaterialTheme.colorScheme.primary)
                            }
                        }
                        Spacer(Modifier.width(10.dp))
                        Column(Modifier.weight(1f, fill = false)) {
                            Text(acc.label, fontWeight = FontWeight.SemiBold, fontSize = 13.sp, maxLines = 2, overflow = TextOverflow.Ellipsis)
                            Text(
                                listOfNotNull(
                                    L.common.active.takeIf { acc.active },
                                    if (signedIn) acc.email ?: L.common.signedIn else L.claude.accountsCard.notSignedIn
                                ).joinToString(" · "),
                                fontSize = 11.5.sp, color = if (acc.active) MaterialTheme.colorScheme.primary else subtle
                            )
                            accounts.sameSignInAs(acc)?.let {
                                Text(L.claude.accountsCard.sameSignIn(it.label), fontSize = 11.5.sp, color = MaterialTheme.colorScheme.error)
                            }
                        }
                    }
                    if (!acc.active) SettingsActions {
                        TextButton(enabled = !busy, onClick = { manager.useAccount(acc.name) },
                            modifier = Modifier.semantics { contentDescription = L.agents.agyAccountsUi.switch + " · " + acc.label }) {
                            Text(L.agents.agyAccountsUi.switch, Modifier.clearAndSetSemantics {})
                        }
                        if (!acc.isDefault) IconButton(enabled = !busy, onClick = { deleting = acc }) {
                            Icon(Icons.Outlined.Delete, L.claude.accountsCard.deleteAccount + " · " + acc.label, tint = subtle, modifier = Modifier.size(18.dp))
                        }
                    }
                }
            }
            Spacer(Modifier.height(10.dp))
            OutlinedButton(enabled = !busy, onClick = { adding = true }) { Text(L.agents.agyAccountsUi.addAccount) }
        }
    }

    if (adding) AddAccountDialog(
        taken = accounts.map { it.name },
        onAdd = { name -> adding = false; manager.addAccount(name) { added -> signingIn = added } },
        onDismiss = { adding = false }
    )
    if (signingIn) ClaudeLoginDialog(manager) { signingIn = false }
    deleting?.let { acc ->
        AlertDialog(
            onDismissRequest = { deleting = null },
            title = { Text(L.claude.accountsCard.deleteTitle(acc.label), modifier = Modifier.semantics { heading() }) },
            text = { Text(L.claude.accountsCard.deleteText) },
            confirmButton = {
                TextButton(onClick = { deleting = null; manager.removeAccount(acc.name) }) {
                    Text(L.common.delete, color = MaterialTheme.colorScheme.error)
                }
            },
            dismissButton = { TextButton(onClick = { deleting = null }) { Text(L.common.cancel) } }
        )
    }
}

@Composable
private fun AddAccountDialog(taken: List<String>, onAdd: (String) -> Unit, onDismiss: () -> Unit) {
    var name by remember { mutableStateOf("") }
    val valid = ClaudeAccount.isValidName(name) && taken.none { it.equals(name, ignoreCase = true) }
    AlertDialog(
        onDismissRequest = onDismiss,
        title = { Text(L.claude.accountsCard.addTitle, modifier = Modifier.semantics { heading() }) },
        text = {
            Column(verticalArrangement = Arrangement.spacedBy(10.dp)) {
                Text(L.claude.accountsCard.addText, fontSize = 13.5.sp)
                OutlinedTextField(
                    value = name, onValueChange = { name = it.trim() }, singleLine = true,
                    isError = name.isNotEmpty() && !valid,
                    label = { Text(L.common.name) },
                    supportingText = { Text(L.claude.accountsCard.nameHint) },
                    modifier = Modifier.fillMaxWidth()
                )
            }
        },
        confirmButton = { TextButton(enabled = valid, onClick = { onAdd(name) }) { Text(L.common.add) } },
        dismissButton = { TextButton(onClick = onDismiss) { Text(L.common.cancel) } }
    )
}

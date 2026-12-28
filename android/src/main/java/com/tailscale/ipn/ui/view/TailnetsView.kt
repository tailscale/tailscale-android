// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause
package com.tailscale.ipn.ui.view

import android.app.Activity
import android.content.Context
import android.content.Intent
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts
import androidx.browser.customtabs.CustomTabsIntent
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ExperimentalLayoutApi
import androidx.compose.foundation.layout.FlowRow
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.sizeIn
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.selection.selectable
import androidx.compose.foundation.selection.selectableGroup
import androidx.compose.foundation.selection.toggleable
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Add
import androidx.compose.material.icons.filled.KeyboardArrowDown
import androidx.compose.material.icons.filled.KeyboardArrowUp
import androidx.compose.material.icons.filled.MoreVert
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.DropdownMenu
import androidx.compose.material3.DropdownMenuItem
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.ListItem
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.RadioButton
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalConfiguration
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.res.painterResource
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.LiveRegionMode
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.clearAndSetSemantics
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.heading
import androidx.compose.ui.semantics.liveRegion
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.semantics.stateDescription
import androidx.compose.ui.unit.dp
import androidx.core.net.toUri
import androidx.lifecycle.compose.LifecycleResumeEffect
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import androidx.lifecycle.viewmodel.compose.viewModel
import com.tailscale.ipn.App
import com.tailscale.ipn.MainActivity
import com.tailscale.ipn.R
import com.tailscale.ipn.ui.components.Header
import com.tailscale.ipn.ui.components.ListItemSwitch
import com.tailscale.ipn.ui.components.ListItemText
import com.tailscale.ipn.ui.components.SimpleActivityIndicator
import com.tailscale.ipn.ui.localapi.Client
import com.tailscale.ipn.ui.model.Ipn
import com.tailscale.ipn.ui.model.Tailnets
import com.tailscale.ipn.ui.notifier.Notifier
import com.tailscale.ipn.ui.theme.listItem
import com.tailscale.ipn.ui.theme.success
import com.tailscale.ipn.ui.util.AndroidTVUtil.isAndroidTV
import com.tailscale.ipn.ui.util.Lists
import com.tailscale.ipn.ui.viewModel.TailnetsViewModel
import com.tailscale.ipn.util.AppRestarter
import com.tailscale.ipn.util.BrowserOpener
import com.tailscale.ipn.util.DebugSettings
import com.tailscale.ipn.util.TSLog
import java.util.concurrent.ConcurrentHashMap
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch
import kotlinx.coroutines.suspendCancellableCoroutine
import kotlinx.coroutines.withTimeoutOrNull

// A pending decision that changes the VPN engine mode and restarts the app.
private data class ModeChange(val enable: Boolean, val connect: Tailnets.Profile? = null)

private enum class AccountAction {
  LOGOUT,
  FORGET,
  PRIMARY,
  SWITCH,
  CONNECT,
  ADD_MULTI,
}

private data class AccountDecision(val profile: Tailnets.Profile, val action: AccountAction)

@Composable
fun TailnetsView(
    onNavigateBack: () -> Unit,
    onNavigateCustomControl: () -> Unit = {},
    onNavigateToAuthKey: () -> Unit = {},
    viewModel: TailnetsViewModel = viewModel(),
) {
  val context = LocalContext.current
  val status by viewModel.status.collectAsStateWithLifecycle()
  val pending by viewModel.pending.collectAsStateWithLifecycle()
  val message by viewModel.message.collectAsStateWithLifecycle()
  val loadError by viewModel.loadError.collectAsStateWithLifecycle()
  var modeChange by remember { mutableStateOf<ModeChange?>(null) }
  var details by remember { mutableStateOf<Tailnets.Profile?>(null) }
  var accountDecision by remember { mutableStateOf<AccountDecision?>(null) }
  var restarting by remember { mutableStateOf(false) }
  var openedLogins by rememberSaveable { mutableStateOf(setOf<String>()) }
  var exportChoice by remember { mutableStateOf(false) }
  var serverChoice by remember { mutableStateOf(false) }
  var includeDestinations by remember { mutableStateOf(false) }
  val scope = rememberCoroutineScope()

  LifecycleResumeEffect(viewModel) {
    viewModel.startPolling()
    onPauseOrDispose { viewModel.stopPolling() }
  }

  // Open each new sign-in page once, as the normal login flow does.
  LaunchedEffect(status?.logins) {
    status?.logins?.forEach { login ->
      val url = login.authURL
      if (login.phase == "needs-login" && url != null && login.profile !in openedLogins) {
        openedLogins = openedLogins + login.profile
        openLoginPage(context, url, login.profile)
      }
    }
  }

  val exportLauncher =
      rememberLauncherForActivityResult(ActivityResultContracts.CreateDocument("text/plain")) { uri
        ->
        if (uri == null) return@rememberLauncherForActivityResult
        viewModel.export(includeDestinations) { text ->
          if (text == null) return@export
          scope.launch {
            try {
              context.contentResolver.openOutputStream(uri)?.use { it.write(text.toByteArray()) }
            } catch (e: Exception) {
              TSLog.e("TailnetsView", "diagnostics export failed: $e")
            }
          }
        }
      }

  TailnetsTheme {
    Scaffold(
        topBar = {
          Header(
              titleRes = R.string.tailnets_title,
              onBack = onNavigateBack,
              isTv = isAndroidTV(),
              actions = {
                TailnetsSignInMenu(
                    status?.active == true,
                    status != null && pending == null && status?.changingPrimary.isNullOrEmpty(),
                    onSingleMode = { modeChange = ModeChange(false) },
                    onCustomControl = onNavigateCustomControl,
                    onAuthKey = onNavigateToAuthKey,
                )
              },
          )
        }
    ) { innerPadding ->
      val s = status
      Column(modifier = Modifier.padding(innerPadding).verticalScroll(rememberScrollState())) {
        if (s == null) {
          if (loadError == null) Lists.InfoItem(stringResource(R.string.tailnets_loading))
          else {
            Lists.InfoItem(stringResource(R.string.tailnets_load_failed))
            ListItemText(
                title = stringResource(R.string.tailnets_retry_load),
                onClick = { viewModel.refresh() },
            )
          }
          return@Column
        }
        if (loadError != null) {
          Lists.InfoItem(stringResource(R.string.tailnets_stale_status))
          ListItemText(
              title = stringResource(R.string.tailnets_retry_load),
              onClick = { viewModel.refresh() },
          )
        }
        if (restarting) {
          Lists.InfoItem(stringResource(R.string.tailnets_restarting))
          return@Column
        }
        val primaryNeedsLogin =
            s.primary.isEmpty() || (!s.active && s.primaryProfile?.state == "NeedsLogin")
        VpnSummary(s, pending, onRetry = viewModel::retryVPN)
        Lists.ItemDivider()
        TailnetsModeSwitch(
            title = stringResource(R.string.tailnets_mode_title),
            subtitle =
                when {
                  s.restartRequired -> stringResource(R.string.tailnets_mode_restart_pending)
                  else -> stringResource(R.string.tailnets_mode_subtitle)
                },
            isOn = s.enabled,
            enabled = pending == null && s.changingPrimary.isEmpty() && s.primary.isNotEmpty(),
            onToggle = { modeChange = ModeChange(enable = it) },
        )
        if (s.restartRequired) {
          ListItemText(
              title = stringResource(R.string.tailnets_restart_now),
              onClick = { modeChange = ModeChange(enable = s.enabled) },
          )
        }

        Column(Modifier.semantics(mergeDescendants = true) { heading() }) {
          Lists.SectionDivider(stringResource(R.string.tailnets_your_tailnets))
        }
        s.profiles.forEach { p ->
          ProfileRow(
              p,
              status = s,
              actionsEnabled = pending == null && s.changingPrimary.isEmpty(),
              onConnect = {
                if (s.active) accountDecision = AccountDecision(p, AccountAction.CONNECT)
                else viewModel.useAccount(p.profile)
              },
              onDisconnect = { viewModel.disconnect(p.profile.ID) },
              onRemoveSaved = { viewModel.removeSaved(p.profile.ID) },
              onDetails = { details = p },
              onMakePrimary = { accountDecision = AccountDecision(p, AccountAction.PRIMARY) },
              onSwitchAccount = { accountDecision = AccountDecision(p, AccountAction.SWITCH) },
          )
          Lists.ItemDivider()
        }
        s.logins.orEmpty().forEach { login ->
          LoginRow(
              login,
              onOpen = { login.authURL?.let { openLoginPage(context, it, login.profile) } },
              onCancel = { viewModel.cancelLogin(login.profile) },
              onDismiss = { viewModel.dismissLogin(login.profile) },
          )
          Lists.ItemDivider()
        }
        AccountSignInRow(
            title =
                stringResource(
                    if (primaryNeedsLogin) {
                      if (s.primary.isEmpty()) R.string.log_in else R.string.tailnets_sign_in_again
                    } else R.string.tailnets_add_account
                ),
            subtitle =
                stringResource(
                    if (primaryNeedsLogin) R.string.tailnets_sign_in_first
                    else R.string.tailnets_add_account_subtitle
                ),
            enabled = pending == null && s.changingPrimary.isEmpty(),
            onClick = {
              when {
                primaryNeedsLogin -> viewModel.loginPrimary()
                !s.active -> {
                  if (s.primaryProfile?.profile?.customControlServerHostname() != null)
                      serverChoice = true
                  else viewModel.addSingleAccount()
                }
                else ->
                    s.primaryProfile?.let {
                      accountDecision = AccountDecision(it, AccountAction.ADD_MULTI)
                    }
              }
            },
        )

        val attached = s.profiles.filter { it.role != Tailnets.ROLE_SAVED }
        TrafficRules(
            s,
            attached,
            enabled = pending == null && s.changingPrimary.isEmpty(),
            onPrefer = viewModel::prefer,
        )

        Diagnostics(
            s,
            onExport = {
              includeDestinations = false
              if (s.destinationDiagnostics && !s.gateway?.recentFailures.isNullOrEmpty()) {
                exportChoice = true
              } else exportLauncher.launch("tailscale-tailnets-diagnostics.txt")
            },
            onClear = viewModel::clearEvents,
            onDestinationDiagnostics = viewModel::setDestinationDiagnostics,
        )
      }
    }

    modeChange?.let { change ->
      ModeChangeDialog(
          change,
          status = status,
          primaryName = primaryName(status),
          onDismiss = { modeChange = null },
          onConfirm = {
            modeChange = null
            viewModel.setEnabled(change.enable, change.connect?.profile?.ID) {
              if (status?.active == change.enable) return@setEnabled
              restarting = true
              (context as? Activity)?.let {
                AppRestarter.restart(it, Notifier.state.value == Ipn.State.Running)
              }
            }
          },
      )
    }
    details?.let { p ->
      ProfileDetailsDialog(
          p,
          status?.active == true,
          pending != null || status?.changingPrimary?.isNotEmpty() == true,
          canMakePrimary = status?.canMakePrimary(p) == true,
          onMakePrimary = {
            details = null
            accountDecision = AccountDecision(p, AccountAction.PRIMARY)
          },
          onDismiss = { details = null },
          onSingleMode = {
            details = null
            modeChange = ModeChange(false)
          },
          onLogin = {
            details = null
            viewModel.loginPrimary()
          },
          onLogout = {
            details = null
            accountDecision = AccountDecision(p, AccountAction.LOGOUT)
          },
          onForget = {
            details = null
            accountDecision = AccountDecision(p, AccountAction.FORGET)
          },
      )
    }
    accountDecision?.let { decision ->
      val p = decision.profile
      val title =
          stringResource(
              when (decision.action) {
                AccountAction.LOGOUT -> R.string.log_out
                AccountAction.FORGET -> R.string.tailnets_forget_account
                AccountAction.PRIMARY -> R.string.tailnets_make_primary
                AccountAction.SWITCH -> R.string.tailnets_switch_account
                AccountAction.CONNECT -> R.string.tailnets_connect
                AccountAction.ADD_MULTI -> R.string.tailnets_add_account
              }
          )
      AlertDialog(
          onDismissRequest = { accountDecision = null },
          title = { Text(title) },
          text = {
            val selected =
                status
                    ?.profiles
                    .orEmpty()
                    .filter { it.role != Tailnets.ROLE_SAVED }
                    .joinToString { it.displayName }
                    .ifEmpty { primaryName(status) }
            val body =
                when (decision.action) {
                  AccountAction.CONNECT ->
                      stringResource(
                          R.string.tailnets_connect_confirmation,
                          p.displayName,
                          selected,
                      )
                  AccountAction.ADD_MULTI ->
                      stringResource(R.string.tailnets_add_multi_confirmation, selected)
                  else ->
                      stringResource(
                          when (decision.action) {
                            AccountAction.LOGOUT -> R.string.tailnets_logout_confirmation
                            AccountAction.FORGET -> R.string.tailnets_forget_confirmation
                            AccountAction.PRIMARY -> R.string.tailnets_primary_confirmation
                            AccountAction.SWITCH -> R.string.tailnets_switch_selection_confirmation
                            else -> error("connection confirmation handled above")
                          },
                          p.displayName,
                      )
                }
            Column(Modifier.verticalScroll(rememberScrollState())) { Text(body) }
          },
          confirmButton = {
            TextButton(
                onClick = {
                  accountDecision = null
                  when (decision.action) {
                    AccountAction.LOGOUT -> viewModel.logoutPrimary()
                    AccountAction.FORGET -> viewModel.forgetAccount(p)
                    AccountAction.PRIMARY -> viewModel.makePrimary(p.profile.ID)
                    AccountAction.SWITCH -> viewModel.switchAccount(p.profile.ID)
                    AccountAction.CONNECT -> viewModel.connect(p.profile.ID)
                    AccountAction.ADD_MULTI ->
                        if (p.profile.customControlServerHostname() != null) serverChoice = true
                        else viewModel.addAccount()
                  }
                }
            ) {
              Text(title)
            }
          },
          dismissButton = {
            TextButton(onClick = { accountDecision = null }) {
              Text(stringResource(R.string.cancel))
            }
          },
      )
    }
    if (exportChoice) {
      AlertDialog(
          onDismissRequest = { exportChoice = false },
          title = { Text(stringResource(R.string.tailnets_export)) },
          text = { Text(stringResource(R.string.tailnets_export_destinations_warning)) },
          confirmButton = {
            TextButton(
                onClick = {
                  exportChoice = false
                  includeDestinations = false
                  exportLauncher.launch("tailscale-tailnets-diagnostics.txt")
                }
            ) {
              Text(stringResource(R.string.tailnets_export_without_destinations))
            }
          },
          dismissButton = {
            TextButton(
                onClick = {
                  exportChoice = false
                  includeDestinations = true
                  exportLauncher.launch("tailscale-tailnets-diagnostics.txt")
                }
            ) {
              Text(stringResource(R.string.tailnets_export_with_destinations))
            }
          },
      )
    }
    if (serverChoice) {
      val host = status?.primaryProfile?.profile?.customControlServerHostname() ?: ""
      AlertDialog(
          onDismissRequest = { serverChoice = false },
          title = { Text(stringResource(R.string.tailnets_add_account)) },
          text = { Text(stringResource(R.string.tailnets_add_account_server_choice)) },
          confirmButton = {
            TextButton(
                onClick = {
                  serverChoice = false
                  if (status?.active == true) viewModel.addAccount()
                  else viewModel.addSingleAccount(status?.primaryProfile?.profile?.ControlURL)
                }
            ) {
              Text(host)
            }
          },
          dismissButton = {
            TextButton(
                onClick = {
                  serverChoice = false
                  if (status?.active == true) viewModel.addAccount(TAILSCALE_CONTROL_URL)
                  else viewModel.addSingleAccount(TAILSCALE_CONTROL_URL)
                }
            ) {
              Text(stringResource(R.string.tailnets_add_account_server_tailscale))
            }
          },
      )
    }
    message?.let { msg ->
      AlertDialog(
          onDismissRequest = viewModel::dismissMessage,
          title = { Text(stringResource(R.string.tailnets_action_failed)) },
          text = { Text(msg) },
          confirmButton = {
            TextButton(onClick = viewModel::dismissMessage) { Text(stringResource(R.string.ok)) }
          },
      )
    }
  }
}

@Composable
internal fun TailnetsSignInMenu(
    active: Boolean,
    enabled: Boolean,
    onSingleMode: () -> Unit,
    onCustomControl: () -> Unit,
    onAuthKey: () -> Unit,
) {
  var expanded by remember { mutableStateOf(false) }
  Box {
    IconButton(
        onClick = { expanded = true },
        enabled = enabled,
        modifier = Modifier.sizeIn(minWidth = 48.dp, minHeight = 48.dp),
    ) {
      Icon(
          Icons.Default.MoreVert,
          contentDescription = stringResource(R.string.tailnets_sign_in_options),
      )
    }
    DropdownMenu(expanded = expanded, onDismissRequest = { expanded = false }) {
      DropdownMenuItem(
          text = { Text(stringResource(R.string.custom_control_menu)) },
          enabled = !active,
          onClick = {
            expanded = false
            onCustomControl()
          },
      )
      DropdownMenuItem(
          text = { Text(stringResource(R.string.auth_key_menu)) },
          enabled = !active,
          onClick = {
            expanded = false
            onAuthKey()
          },
      )
      if (active)
          DropdownMenuItem(
              text = { Text(stringResource(R.string.tailnets_manage_primary)) },
              onClick = {
                expanded = false
                onSingleMode()
              },
          )
    }
  }
}

@Composable
internal fun VpnSummary(s: Tailnets.Status, pending: String?, onRetry: () -> Unit) {
  val running = s.profiles.count(s::isConnected)
  val (headline, color) =
      if (!s.active) {
        if (s.primaryProfile?.let(s::isConnected) == true)
            stringResource(R.string.tailnets_vpn_single_connected) to
                tailnetsConnectedColor(MaterialTheme.colorScheme.surface)
        else
            stringResource(R.string.tailnets_state_disconnected) to
                MaterialTheme.colorScheme.onSurfaceVariant
      } else
          when (s.vpn.state) {
            "forwarding" ->
                if (s.forwarding)
                    stringResource(R.string.tailnets_vpn_forwarding, running) to
                        tailnetsConnectedColor(MaterialTheme.colorScheme.surface)
                else
                    stringResource(R.string.tailnets_vpn_not_ready) to
                        MaterialTheme.colorScheme.onSurfaceVariant
            "starting" -> s.vpn.message to MaterialTheme.colorScheme.onSurfaceVariant
            "paused",
            "stopped",
            "degraded" ->
                stringResource(R.string.tailnets_vpn_needs_attention) to
                    MaterialTheme.colorScheme.error
            else -> s.vpn.message to MaterialTheme.colorScheme.onSurfaceVariant
          }
  ListItem(
      modifier = Modifier.semantics { liveRegion = LiveRegionMode.Polite },
      colors = MaterialTheme.colorScheme.listItem,
      headlineContent = { Text(stringResource(R.string.tailnets_vpn_title)) },
      supportingContent = {
        Column {
          Text(headline, style = MaterialTheme.typography.bodyMedium, color = color)
          if (s.vpn.needsAttention) {
            Text(s.vpn.message, style = MaterialTheme.typography.bodySmall)
            s.vpn.cause?.let {
              Text(
                  stringResource(R.string.tailnets_cause, it),
                  style = MaterialTheme.typography.bodySmall,
                  color = MaterialTheme.colorScheme.onSurfaceVariant,
              )
            }
          }
        }
      },
      trailingContent =
          if (s.vpn.canRetry) {
            {
              TextButton(enabled = pending == null, onClick = onRetry) {
                Text(stringResource(R.string.tailnets_retry_vpn))
              }
            }
          } else null,
  )
}

@Composable
private fun stateLabel(p: Tailnets.Profile, s: Tailnets.Status): String =
    when {
      p.busy == "connecting" -> stringResource(R.string.tailnets_state_connecting)
      p.busy == "disconnecting" -> stringResource(R.string.tailnets_state_disconnecting)
      p.savedSelection && s.vpn.state == "stopped" ->
          stringResource(R.string.tailnets_state_restore_failed)
      p.savedSelection -> stringResource(R.string.tailnets_state_restores)
      p.role == Tailnets.ROLE_SAVED -> stringResource(R.string.tailnets_state_saved)
      s.isConnected(p) -> stringResource(R.string.tailnets_state_connected)
      p.running -> stringResource(R.string.tailnets_state_traffic_paused)
      p.state == "NeedsLogin" -> stringResource(R.string.tailnets_state_needs_login)
      p.state == "NeedsMachineAuth" -> stringResource(R.string.tailnets_state_needs_approval)
      p.state == "Starting" || p.state == "NoState" ->
          stringResource(R.string.tailnets_state_connecting)
      else -> stringResource(R.string.tailnets_state_disconnected)
    }

@Composable
internal fun AccountSignInRow(
    title: String,
    subtitle: String,
    enabled: Boolean,
    onClick: () -> Unit,
) {
  ListItem(
      modifier = Modifier.clickable(enabled = enabled, role = Role.Button, onClick = onClick),
      colors = MaterialTheme.colorScheme.listItem,
      leadingContent = { Icon(Icons.Default.Add, contentDescription = null) },
      headlineContent = { Text(title) },
      supportingContent = {
        Text(
            subtitle,
            style = MaterialTheme.typography.bodySmall,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
        )
      },
  )
}

@Composable
internal fun ProfileRow(
    p: Tailnets.Profile,
    status: Tailnets.Status,
    actionsEnabled: Boolean,
    onConnect: () -> Unit,
    onDisconnect: () -> Unit,
    onRemoveSaved: () -> Unit,
    onDetails: () -> Unit,
    onMakePrimary: (() -> Unit)? = null,
    onSwitchAccount: (() -> Unit)? = null,
) {
  val detailsLabel = stringResource(R.string.tailnets_account_details, p.displayName)
  val stateColor =
      when {
        p.error != null -> MaterialTheme.colorScheme.error
        status.isConnected(p) -> tailnetsConnectedColor(MaterialTheme.colorScheme.surface)
        p.running -> tailnetsPausedColor(MaterialTheme.colorScheme.surface)
        else -> MaterialTheme.colorScheme.onSurfaceVariant
      }
  // Choose a stable layout from available space/text scale, not measured
  // wrapping, which could oscillate when moving Details changes the width.
  val largeText =
      LocalDensity.current.fontScale > 1.3f || LocalConfiguration.current.screenWidthDp < 320
  val firstLineInset =
      if (largeText)
          with(LocalDensity.current) {
            ((MaterialTheme.typography.titleMedium.lineHeight.toDp() - 36.dp) / 2).coerceAtLeast(
                0.dp
            )
          }
      else 0.dp
  val details: @Composable () -> Unit = {
    TextButton(
        onClick = onDetails,
        enabled = actionsEnabled,
        modifier = Modifier.sizeIn(minWidth = 48.dp, minHeight = 48.dp),
    ) {
      Text(
          stringResource(R.string.tailnets_details),
          modifier = Modifier.semantics { contentDescription = detailsLabel },
      )
    }
  }
  ListItem(
      modifier = Modifier.semantics(mergeDescendants = true) {},
      colors = MaterialTheme.colorScheme.listItem,
      headlineContent = {
        Row(
            Modifier.fillMaxWidth(),
            verticalAlignment = if (largeText) Alignment.Top else Alignment.CenterVertically,
        ) {
          Box(Modifier.padding(top = firstLineInset).testTag("tailnet-avatar-${p.profile.ID}")) {
            Avatar(profile = p.profile, size = 36, isTv = isAndroidTV(), decorative = true)
          }
          Spacer(Modifier.width(16.dp))
          Text(
              p.displayName,
              style = MaterialTheme.typography.titleMedium,
              modifier = Modifier.weight(1f).testTag("tailnet-heading-${p.profile.ID}"),
          )
          if (!largeText) {
            Spacer(Modifier.width(8.dp))
            details()
          }
        }
      },
      supportingContent = {
        Column(Modifier.padding(start = 52.dp)) {
          Text(p.profile.UserProfile.LoginName, style = MaterialTheme.typography.bodySmall)
          Text(
              stateLabel(p, status),
              style = MaterialTheme.typography.bodySmall,
              color = stateColor,
          )
          if (p.role == Tailnets.ROLE_PRIMARY || (p.defaultDNS && status.active)) {
            Text(
                stringResource(
                    if (p.role == Tailnets.ROLE_PRIMARY) {
                      if (status.active) R.string.tailnets_primary_default_dns
                      else R.string.tailnets_primary
                    } else R.string.tailnets_default_dns
                ),
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
          }
          p.error?.let {
            Text(
                it,
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.error,
            )
          }
          ProfileRowActions(
              p,
              status,
              actionsEnabled,
              onConnect,
              onDisconnect,
              onRemoveSaved,
              onMakePrimary,
              onSwitchAccount,
              details = if (largeText) details else null,
          )
        }
      },
  )
}

@OptIn(ExperimentalLayoutApi::class)
@Composable
private fun ProfileRowActions(
    p: Tailnets.Profile,
    status: Tailnets.Status,
    actionsEnabled: Boolean,
    onConnect: () -> Unit,
    onDisconnect: () -> Unit,
    onRemoveSaved: () -> Unit,
    onMakePrimary: (() -> Unit)?,
    onSwitchAccount: (() -> Unit)?,
    details: (@Composable () -> Unit)? = null,
) {
  FlowRow {
    details?.invoke()
    when {
      p.busy != null -> SimpleActivityIndicator(size = 24)
      p.role == Tailnets.ROLE_PRIMARY -> Unit
      p.role == Tailnets.ROLE_ATTACHED ->
          ProfileAction(
              R.string.tailnets_disconnect,
              R.string.tailnets_disconnect_account,
              p.displayName,
              actionsEnabled,
              onDisconnect,
          )
      // Without a composition, an account that keeps the restore from
      // succeeding can be left out of it; it stays saved.
      p.savedSelection && !status.composed ->
          ProfileAction(
              R.string.tailnets_remove_saved,
              R.string.tailnets_remove_saved_account,
              p.displayName,
              actionsEnabled,
              onRemoveSaved,
          )
      else ->
          ProfileAction(
              if (status.active) R.string.tailnets_connect else R.string.tailnets_use_account,
              if (status.active) R.string.tailnets_connect_account
              else R.string.tailnets_use_named_account,
              p.displayName,
              actionsEnabled,
              onConnect,
          )
    }
    if (onMakePrimary != null && status.active && p.role == Tailnets.ROLE_ATTACHED) {
      ProfileAction(
          R.string.tailnets_make_primary,
          R.string.tailnets_make_named_primary,
          p.displayName,
          actionsEnabled && status.canMakePrimary(p),
          onMakePrimary,
      )
    }
    if (
        onSwitchAccount != null &&
            status.active &&
            (p.role == Tailnets.ROLE_SAVED ||
                (!status.forwarding && p.role == Tailnets.ROLE_ATTACHED))
    ) {
      ProfileAction(
          R.string.tailnets_switch_account,
          R.string.tailnets_switch_named_account,
          p.displayName,
          actionsEnabled && status.canSwitchAccount(p),
          onSwitchAccount,
      )
    }
  }
}

@Composable
private fun LoginRow(
    login: Tailnets.Login,
    onOpen: () -> Unit,
    onCancel: () -> Unit,
    onDismiss: () -> Unit,
) {
  val (text, color) =
      when (login.phase) {
        "starting" ->
            stringResource(R.string.tailnets_login_starting) to
                MaterialTheme.colorScheme.onSurfaceVariant
        "needs-login" ->
            stringResource(R.string.tailnets_login_needs_login) to
                MaterialTheme.colorScheme.onSurfaceVariant
        "needs-approval" ->
            stringResource(R.string.tailnets_state_needs_approval) to
                tailnetsPausedColor(MaterialTheme.colorScheme.surface)
        "attached" ->
            stringResource(R.string.tailnets_login_attached, login.name ?: "") to
                tailnetsConnectedColor(MaterialTheme.colorScheme.surface)
        "canceled" ->
            stringResource(R.string.tailnets_login_canceled) to
                MaterialTheme.colorScheme.onSurfaceVariant
        // Core errors may contain server details; show a plain failure.
        else -> stringResource(R.string.tailnets_login_failed) to MaterialTheme.colorScheme.error
      }
  ListItem(
      colors = MaterialTheme.colorScheme.listItem,
      leadingContent = {
        if (!login.finished) SimpleActivityIndicator(size = 24)
        else Icon(Icons.Default.Add, contentDescription = null)
      },
      headlineContent = { Text(stringResource(R.string.tailnets_add_account)) },
      supportingContent = { Text(text, style = MaterialTheme.typography.bodySmall, color = color) },
      trailingContent = {
        Row {
          if (login.phase == "needs-login" && login.authURL != null) {
            TextButton(onClick = onOpen) { Text(stringResource(R.string.tailnets_login_open)) }
          }
          if (login.finished) {
            TextButton(onClick = onDismiss) { Text(stringResource(R.string.ok)) }
          } else {
            TextButton(onClick = onCancel) { Text(stringResource(R.string.cancel)) }
          }
        }
      },
  )
}

@Composable
internal fun TrafficRules(
    s: Tailnets.Status,
    attached: List<Tailnets.Profile>,
    enabled: Boolean,
    onPrefer: (String) -> Unit,
) {
  val overlaps = s.overlaps.orEmpty()
  if (!s.active || !s.composed || attached.size < 2 || overlaps.isEmpty()) return
  var help by remember { mutableStateOf(false) }
  val helpLabel = stringResource(R.string.tailnets_traffic_rules_help)
  Lists.SectionDivider()
  Row(
      Modifier.fillMaxWidth().padding(start = 16.dp, end = 8.dp),
      verticalAlignment = Alignment.CenterVertically,
  ) {
    Text(
        stringResource(R.string.tailnets_traffic_rules),
        modifier = Modifier.weight(1f).semantics { heading() },
        style = MaterialTheme.typography.titleMedium,
    )
    IconButton(
        onClick = { help = true },
        modifier =
            Modifier.sizeIn(minWidth = 48.dp, minHeight = 48.dp).semantics {
              contentDescription = helpLabel
            },
    ) {
      Icon(painterResource(R.drawable.help_outline), contentDescription = null)
    }
  }
  val unknown = stringResource(R.string.tailnets_unknown)
  overlaps.forEach { o ->
    ListItemText(
        title = o.prefix,
        subtitle =
            if (o.selected.isEmpty())
                stringResource(
                    R.string.tailnets_overlap_varies,
                    o.profiles.joinToString(" & ") { s.nameOf(it) ?: unknown },
                )
            else
                stringResource(
                    R.string.tailnets_overlap,
                    o.profiles.joinToString(" & ") { s.nameOf(it) ?: unknown },
                    s.nameOf(o.selected) ?: unknown,
                ),
    )
  }
  Text(
      stringResource(R.string.tailnets_prefer_title),
      modifier = Modifier.padding(start = 16.dp, top = 8.dp).semantics { heading() },
      style = MaterialTheme.typography.titleSmall,
  )
  Column(Modifier.selectableGroup()) {
    attached.forEach { p ->
      ListItem(
          modifier =
              Modifier.selectable(
                  selected = p.preferred,
                  enabled = enabled,
                  role = Role.RadioButton,
                  onClick = { if (!p.preferred) onPrefer(p.profile.ID) },
              ),
          colors = MaterialTheme.colorScheme.listItem,
          headlineContent = { Text(p.displayName) },
          trailingContent = {
            RadioButton(
                selected = p.preferred,
                onClick = null,
                enabled = enabled,
                modifier = Modifier.clearAndSetSemantics {},
            )
          },
      )
    }
  }
  if (help)
      AlertDialog(
          onDismissRequest = { help = false },
          title = { Text(stringResource(R.string.tailnets_traffic_rules)) },
          text = {
            Column(Modifier.verticalScroll(rememberScrollState())) {
              Text(stringResource(R.string.tailnets_prefer_caption))
            }
          },
          confirmButton = {
            TextButton(onClick = { help = false }) { Text(stringResource(R.string.ok)) }
          },
      )
}

@Composable
internal fun TailnetsModeSwitch(
    title: String,
    subtitle: String,
    isOn: Boolean,
    enabled: Boolean = true,
    onToggle: (Boolean) -> Unit,
) {
  ListItem(
      modifier =
          Modifier.toggleable(
              value = isOn,
              enabled = enabled,
              role = Role.Switch,
              onValueChange = onToggle,
          ),
      colors = MaterialTheme.colorScheme.listItem,
      headlineContent = { Text(title, style = MaterialTheme.typography.bodyMedium) },
      supportingContent = {
        Text(
            subtitle,
            style = MaterialTheme.typography.bodySmall,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
        )
      },
      trailingContent = { TintedSwitch(checked = isOn, onCheckedChange = null, enabled = enabled) },
  )
}

@Composable
private fun ProfileAction(
    text: Int,
    description: Int,
    name: String,
    enabled: Boolean,
    onClick: () -> Unit,
) {
  val label = stringResource(description, name)
  TextButton(
      enabled = enabled,
      onClick = onClick,
      modifier = Modifier.sizeIn(minWidth = 48.dp, minHeight = 48.dp),
  ) {
    Text(stringResource(text), modifier = Modifier.semantics { contentDescription = label })
  }
}

@Composable
internal fun Diagnostics(
    s: Tailnets.Status,
    onExport: () -> Unit,
    onClear: () -> Unit,
    onDestinationDiagnostics: (Boolean) -> Unit,
) {
  val context = LocalContext.current
  var expanded by rememberSaveable { mutableStateOf(false) }
  val expansionState =
      stringResource(if (expanded) R.string.tailnets_expanded else R.string.tailnets_collapsed)
  Lists.SectionDivider()
  ListItem(
      modifier =
          Modifier.clickable(role = Role.Button) { expanded = !expanded }
              .semantics { stateDescription = expansionState },
      colors = MaterialTheme.colorScheme.listItem,
      headlineContent = { Text(stringResource(R.string.tailnets_diagnostics)) },
      trailingContent = {
        Icon(
            if (expanded) Icons.Default.KeyboardArrowUp else Icons.Default.KeyboardArrowDown,
            contentDescription = null,
        )
      },
  )
  if (!expanded) return

  // Addresses: the transport-only VPN interface versus the device's networks.
  Lists.MutedHeader(stringResource(R.string.tailnets_addresses))
  ListItemText(
      title = stringResource(R.string.tailnets_vpn_interface, s.interfaceAddresses.joinToString()),
      subtitle = stringResource(R.string.tailnets_vpn_interface_explainer),
  )
  val underlay = remember(s.network) { DebugSettings.underlayNetworks(context) }
  underlay.forEach { u ->
    ListItemText(
        title = u.transport + (u.iface?.let { " ($it)" } ?: ""),
        subtitle = u.addresses.joinToString().ifEmpty { "-" },
    )
  }
  if (underlay.isEmpty()) {
    ListItemText(title = stringResource(R.string.tailnets_no_underlay))
  }
  s.profiles
      .filter { it.role != Tailnets.ROLE_SAVED }
      .forEach { p ->
        ListItemText(
            title = stringResource(R.string.tailnets_profile_addresses, p.displayName),
            subtitle = p.addresses.orEmpty().joinToString().ifEmpty { "-" },
        )
      }

  Lists.MutedHeader(stringResource(R.string.tailnets_forwarding))
  s.gateway?.let { g ->
    ListItemText(
        title =
            stringResource(R.string.tailnets_gateway_flows, g.activeFlows, g.tcpFlows, g.udpFlows),
        subtitle =
            stringResource(
                R.string.tailnets_gateway_errors,
                g.dialFailures,
                g.rejectedFlows,
                g.writeErrors,
                g.readErrors,
            ) + (g.lastWriteError?.let { "\n" + it } ?: ""),
    )
  } ?: ListItemText(title = stringResource(R.string.tailnets_gateway_not_running))
  s.dns?.let { d ->
    ListItemText(
        title =
            stringResource(
                R.string.tailnets_dns_counts,
                d.queries,
                d.failures,
                d.suppressedAnswers,
            ),
        subtitle = stringResource(R.string.tailnets_dns_counts_explainer),
    )
  }
  ListItemSwitch(
      title = stringResource(R.string.tailnets_destination_diagnostics),
      subtitle = stringResource(R.string.tailnets_destination_diagnostics_subtitle),
      isOn = s.destinationDiagnostics,
      onToggle = onDestinationDiagnostics,
  )
  s.gateway?.recentFailures?.takeLast(10)?.forEach { f ->
    ListItemText(title = "${f.proto} ${f.destination}", subtitle = f.error)
  }

  DebugOptions()

  Lists.MutedHeader(stringResource(R.string.tailnets_recent_events))
  val events = s.events.orEmpty()
  if (events.isEmpty()) ListItemText(title = stringResource(R.string.tailnets_no_events))
  events.take(25).forEach { e ->
    ListItemText(
        title =
            (e.profile?.let { "[${s.nameOf(it) ?: it}] " } ?: "") +
                e.message +
                (if (e.repeats > 0) " (×${e.repeats + 1})" else ""),
        subtitle =
            "${e.at.take(19).replace('T', ' ')} · ${e.kind}" + (e.cause?.let { " · $it" } ?: ""),
        destructive = e.level == "error",
    )
  }
  ListItemText(title = stringResource(R.string.tailnets_export), onClick = onExport)
  ListItemText(title = stringResource(R.string.tailnets_clear_events), onClick = onClear)
}

@Composable
private fun DebugOptions() {
  val context = LocalContext.current
  val keepScreenOn by DebugSettings.keepScreenOn.collectAsStateWithLifecycle()
  var debug by remember { mutableStateOf(DebugSettings.status(context)) }
  LaunchedEffect(Unit) {
    while (true) {
      debug = DebugSettings.status(context)
      delay(2000)
    }
  }
  fun onOff(v: Boolean?) =
      when (v) {
        true -> context.getString(R.string.tailnets_on)
        false -> context.getString(R.string.tailnets_off)
        null -> context.getString(R.string.tailnets_unknown)
      }
  Lists.MutedHeader(stringResource(R.string.tailnets_debugging))
  ListItemText(
      title = stringResource(R.string.tailnets_debug_build, onOff(debug.appDebuggable)),
      subtitle =
          stringResource(R.string.tailnets_debug_adb, onOff(debug.adbEnabled)) +
              "\n" +
              stringResource(
                  R.string.tailnets_debug_wireless_adb,
                  onOff(debug.wirelessAdbEnabled),
              ) +
              "\n" +
              stringResource(
                  R.string.tailnets_debug_debugger,
                  if (debug.waitingForDebugger)
                      context.getString(R.string.tailnets_debugger_waiting)
                  else onOff(debug.debuggerAttached),
              ),
  )
  if (DebugSettings.supported) {
    ListItemSwitch(
        title = stringResource(R.string.tailnets_keep_screen_on),
        subtitle = stringResource(R.string.tailnets_keep_screen_on_subtitle),
        isOn = keepScreenOn,
        onToggle = { DebugSettings.setKeepScreenOn(context, it) },
    )
  }
}

// Preferences the simultaneous mode does not support. They would pause VPN
// traffic after the restart, so they are named before restarting.
@Composable
private fun unsupportedPrefs(prefs: Ipn.Prefs?): List<String> {
  if (prefs == null) return emptyList()
  return buildList {
    if (prefs.activeExitNodeID != null) add(stringResource(R.string.tailnets_unsupported_exit_node))
    if (!prefs.AdvertiseRoutes.isNullOrEmpty())
        add(stringResource(R.string.tailnets_unsupported_advertise_routes))
    if (!prefs.CorpDNS) add(stringResource(R.string.tailnets_unsupported_dns_off))
  }
}

@Composable
private fun ModeChangeDialog(
    change: ModeChange,
    status: Tailnets.Status?,
    primaryName: String,
    onDismiss: () -> Unit,
    onConfirm: () -> Unit,
) {
  val prefs by Notifier.prefs.collectAsStateWithLifecycle()
  val blocked = if (change.enable) unsupportedPrefs(prefs) else emptyList()
  val title =
      when {
        change.connect != null ->
            stringResource(
                R.string.tailnets_connect_alongside,
                change.connect.displayName,
                primaryName,
            )
        change.enable -> stringResource(R.string.tailnets_enable_title)
        else -> stringResource(R.string.tailnets_disable_title)
      }
  val body =
      if (change.enable) stringResource(R.string.tailnets_enable_body, primaryName)
      else stringResource(R.string.tailnets_disable_body)
  // Accounts the restarted app connects alongside the primary.
  val restores =
      if (!change.enable) emptyList()
      else
          (status?.profiles.orEmpty().filter {
                it.role == Tailnets.ROLE_ATTACHED || it.savedSelection
              } + listOfNotNull(change.connect))
              .map { it.displayName }
              .distinct()
  AlertDialog(
      onDismissRequest = onDismiss,
      title = { Text(title) },
      text = {
        Column {
          Text(body)
          if (restores.isNotEmpty()) {
            Text(
                stringResource(R.string.tailnets_restores_after_restart, restores.joinToString()),
                modifier = Modifier.padding(top = 12.dp),
            )
          }
          if (blocked.isNotEmpty()) {
            Text(
                stringResource(R.string.tailnets_unsupported_prefs, blocked.joinToString()),
                modifier = Modifier.padding(top = 12.dp),
                color = MaterialTheme.colorScheme.error,
            )
          }
          Text(
              stringResource(R.string.tailnets_restart_notice),
              modifier = Modifier.padding(top = 12.dp),
              style = MaterialTheme.typography.bodySmall,
              color = MaterialTheme.colorScheme.onSurfaceVariant,
          )
        }
      },
      confirmButton = {
        TextButton(enabled = blocked.isEmpty(), onClick = onConfirm) {
          Text(
              stringResource(
                  when {
                    change.connect != null -> R.string.tailnets_enable_and_connect
                    change.enable -> R.string.tailnets_enable
                    else -> R.string.tailnets_disable
                  }
              )
          )
        }
      },
      dismissButton = { TextButton(onClick = onDismiss) { Text(stringResource(R.string.cancel)) } },
  )
}

@Composable
private fun ProfileDetailsDialog(
    p: Tailnets.Profile,
    active: Boolean,
    busy: Boolean,
    canMakePrimary: Boolean,
    onMakePrimary: () -> Unit,
    onDismiss: () -> Unit,
    onSingleMode: () -> Unit,
    onLogin: () -> Unit,
    onLogout: () -> Unit,
    onForget: () -> Unit,
) {
  AlertDialog(
      onDismissRequest = onDismiss,
      title = { Text(p.displayName) },
      text = {
        Column(Modifier.verticalScroll(rememberScrollState())) {
          Text(p.profile.UserProfile.LoginName)
          p.profile.customControlServerHostname()?.let { Text(it) }
          if (!p.addresses.isNullOrEmpty()) {
            Text(stringResource(R.string.tailnets_detail_addresses, p.addresses.joinToString()))
          }
          p.magicDNSSuffix
              ?.takeIf { it.isNotEmpty() }
              ?.let { Text(stringResource(R.string.tailnets_detail_magicdns, it)) }
          Text(
              stringResource(
                  if (p.defaultDNS) R.string.tailnets_detail_dns_default
                  else R.string.tailnets_detail_dns_split
              )
          )
          Text(
              stringResource(
                  when (p.taildrop) {
                    "primary" -> R.string.tailnets_detail_taildrop_primary
                    "ready" -> R.string.tailnets_detail_taildrop_profile
                    "needs-folder" -> R.string.tailnets_detail_taildrop_needs_folder
                    "checking-folder" -> R.string.tailnets_detail_taildrop_checking_folder
                    null -> R.string.tailnets_detail_taildrop_unknown
                    else -> R.string.tailnets_detail_taildrop_unavailable
                  }
              )
          )
          if (active && p.role == Tailnets.ROLE_ATTACHED) {
            TextButton(enabled = !busy && canMakePrimary, onClick = onMakePrimary) {
              Text(stringResource(R.string.tailnets_make_primary))
            }
          }
          if (p.role == Tailnets.ROLE_PRIMARY) {
            if (active) {
              Text(stringResource(R.string.tailnets_primary_management_hint))
              TextButton(enabled = !busy, onClick = onSingleMode) {
                Text(stringResource(R.string.tailnets_manage_primary))
              }
            } else {
              TextButton(enabled = !busy, onClick = onLogin) {
                Text(stringResource(R.string.tailnets_sign_in_again))
              }
              TextButton(enabled = !busy, onClick = onLogout) {
                Text(stringResource(R.string.log_out))
              }
            }
          }
          if (p.role == Tailnets.ROLE_SAVED && !p.savedSelection) {
            TextButton(enabled = !busy, onClick = onForget) {
              Text(stringResource(R.string.tailnets_forget_account))
            }
          }
        }
      },
      confirmButton = { TextButton(onClick = onDismiss) { Text(stringResource(R.string.ok)) } },
  )
}

// Opens a secondary login's sign-in page in a custom tab, like the primary
// login flow, and brings the app back once that profile attaches. The primary
// stays connected meanwhile, so this cannot reuse MainActivity's state watch.
private fun openLoginPage(context: Context, url: String, profile: String) {
  val uri = url.toUri()
  val opened =
      (context as? Activity)?.let {
        try {
          CustomTabsIntent.Builder().build().launchUrl(it, uri)
          true
        } catch (_: Exception) {
          false
        }
      } ?: false
  if (!opened && !BrowserOpener.openInDefaultBrowser(context, uri)) {
    TSLog.e("TailnetsView", "could not open sign-in page")
    return
  }
  LoginReturnWatcher.watch(profile)
}

// Watches each pending secondary login once, however often its page is
// opened, and returns to the app once when it attaches. A watch ends when the
// login finishes, disappears (including when the mode is turned off), or
// status cannot be read.
private object LoginReturnWatcher {
  private val watching = ConcurrentHashMap<String, Job>()

  fun watch(profile: String) {
    val app = App.get()
    watching.compute(profile) { _, job ->
      job?.takeIf { it.isActive }
          ?: app.applicationScope.launch {
            try {
              if (awaitLogin(Client(this), profile)?.phase == "attached") returnToApp(app)
            } finally {
              watching.remove(profile, coroutineContext[Job])
            }
          }
    }
  }

  private suspend fun awaitLogin(client: Client, profile: String): Tailnets.Login? =
      withTimeoutOrNull(15 * 60 * 1000L) {
        while (true) {
          val st = suspendCancellableCoroutine { cont ->
            client.tailnets { r ->
              if (cont.isActive) cont.resumeWith(Result.success(r.getOrNull()))
            }
          }
          if (st == null || !st.active) return@withTimeoutOrNull null
          val login = st.logins?.firstOrNull { it.profile == profile }
          if (login == null || login.finished) return@withTimeoutOrNull login
          delay(1000)
        }
        @Suppress("UNREACHABLE_CODE") null
      }

  private fun returnToApp(app: App) {
    val intent =
        Intent(app, MainActivity::class.java).apply {
          addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_CLEAR_TOP)
          putExtra(AppRestarter.EXTRA_OPEN_TAILNETS, true)
        }
    try {
      app.startActivity(intent)
    } catch (e: Exception) {
      TSLog.e("TailnetsView", "could not return to app after login: $e")
    }
  }
}

// The coordination server used when the primary is on Tailscale's.
private const val TAILSCALE_CONTROL_URL = "https://controlplane.tailscale.com"

@Composable
private fun primaryName(s: Tailnets.Status?): String =
    s?.primaryProfile?.displayName?.takeIf { it.isNotEmpty() }
        ?: stringResource(R.string.tailnets_current_account)

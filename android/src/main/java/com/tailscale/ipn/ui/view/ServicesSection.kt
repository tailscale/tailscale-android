// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package com.tailscale.ipn.ui.view

import androidx.compose.foundation.ExperimentalFoundationApi
import androidx.compose.foundation.background
import androidx.compose.foundation.combinedClickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.lazy.LazyListScope
import androidx.compose.material3.DropdownMenu
import androidx.compose.material3.DropdownMenuItem
import androidx.compose.material3.Icon
import androidx.compose.material3.ListItem
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalClipboardManager
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.painterResource
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import com.tailscale.ipn.R
import com.tailscale.ipn.ui.model.ServiceDetails
import com.tailscale.ipn.ui.theme.listItem
import com.tailscale.ipn.ui.util.AndroidTVUtil.isAndroidTV
import com.tailscale.ipn.ui.util.Lists
import com.tailscale.ipn.ui.util.itemsWithDividers
import com.tailscale.ipn.ui.util.openExternalUri
import com.tailscale.ipn.ui.util.sshTarget
import com.tailscale.ipn.ui.viewModel.MainViewModel

// Adds a "Services" section listing the Tailscale Services this node can access.
@OptIn(ExperimentalFoundationApi::class)
fun LazyListScope.servicesSection(
    services: List<ServiceDetails>,
    magicDNSSuffix: String?,
    viewModel: MainViewModel,
    leadingDivider: Boolean,
) {
  if (services.isEmpty()) return
  if (leadingDivider) {
    item(key = "services_divider") { Lists.ItemDivider() }
  }
  if (isAndroidTV()) {
    item(key = "services_header") { ServicesSectionHeader() }
  } else {
    stickyHeader(key = "services_header") { ServicesSectionHeader() }
  }
  itemsWithDividers(services, key = { "service_${it.Name}" }) { service ->
    ServiceListItem(service, magicDNSSuffix, viewModel)
  }
}

@Composable
private fun ServicesSectionHeader() {
  Spacer(Modifier.height(16.dp).fillMaxSize().background(color = MaterialTheme.colorScheme.surface))
  Lists.LargeTitle(
      stringResource(R.string.services),
      bottomPadding = 8.dp,
      focusable = isAndroidTV(),
      style = MaterialTheme.typography.titleLarge,
      fontWeight = FontWeight.SemiBold,
  )
}

@Composable
private fun ServiceListItem(
    service: ServiceDetails,
    magicDNSSuffix: String?,
    viewModel: MainViewModel,
) {
  var menuExpanded by remember { mutableStateOf(false) }
  val hostname = service.hostname(magicDNSSuffix)
  val ports = service.Ports.orEmpty().joinToString(", ")
  val types = service.actionTypes.joinToString(", ")

  ListItem(
      modifier =
          Modifier.combinedClickable(
              onClick = { menuExpanded = true },
              onLongClick = { menuExpanded = true },
          ),
      colors = MaterialTheme.colorScheme.listItem,
      headlineContent = {
        Row(
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.spacedBy(8.dp),
        ) {
          Icon(
              painter = painterResource(R.drawable.globe),
              contentDescription = null,
              modifier = Modifier.size(16.dp),
              tint = MaterialTheme.colorScheme.onSurfaceVariant,
          )
          Text(text = service.label, style = MaterialTheme.typography.titleMedium)
          if (menuExpanded) {
            ServiceDropdownMenu(service, magicDNSSuffix, viewModel) { menuExpanded = false }
          }
        }
      },
      supportingContent = {
        Text(
            text =
                listOfNotNull(hostname ?: service.primaryAddress, ports.ifEmpty { null })
                    .joinToString(" · "),
            style =
                MaterialTheme.typography.bodyMedium.copy(
                    lineHeight = MaterialTheme.typography.titleMedium.lineHeight
                ),
        )
      },
      trailingContent =
          types
              .ifEmpty { null }
              ?.let {
                {
                  Text(
                      text = it,
                      style = MaterialTheme.typography.bodySmall,
                      color = MaterialTheme.colorScheme.onSurfaceVariant,
                  )
                }
              },
  )
}

@Composable
private fun ServiceDropdownMenu(
    service: ServiceDetails,
    magicDNSSuffix: String?,
    viewModel: MainViewModel,
    onDismiss: () -> Unit,
) {
  val context = LocalContext.current
  val clipboardManager = LocalClipboardManager.current
  val url = service.httpURL(magicDNSSuffix)
  val sshTarget = service.sshTarget(magicDNSSuffix)
  val hostname = service.hostname(magicDNSSuffix)
  val address = service.primaryIPv4Address ?: service.primaryAddress

  DropdownMenu(expanded = true, onDismissRequest = onDismiss) {
    url?.let {
      DropdownMenuItem(
          leadingIcon = {
            Icon(painter = painterResource(R.drawable.link), contentDescription = null)
          },
          text = { Text(text = stringResource(R.string.open_in_browser)) },
          onClick = {
            onDismiss()
            openExternalUri(context, it)
          },
      )
    }
    sshTarget?.let {
      DropdownMenuItem(
          leadingIcon = {
            Icon(painter = painterResource(R.drawable.computer), contentDescription = null)
          },
          text = { Text(text = stringResource(R.string.open_ssh_session)) },
          onClick = {
            onDismiss()
            viewModel.requestSsh(it)
          },
      )
    }
    hostname?.let {
      DropdownMenuItem(
          leadingIcon = {
            Icon(painter = painterResource(R.drawable.clipboard), contentDescription = null)
          },
          text = { Text(text = stringResource(R.string.copy_magic_dns_address)) },
          onClick = {
            viewModel.copyText(it, clipboardManager)
            onDismiss()
          },
      )
    }
    address?.let {
      DropdownMenuItem(
          leadingIcon = {
            Icon(painter = painterResource(R.drawable.clipboard), contentDescription = null)
          },
          text = { Text(text = stringResource(R.string.copy_service_ip_address)) },
          onClick = {
            viewModel.copyText(it, clipboardManager)
            onDismiss()
          },
      )
    }
  }
}

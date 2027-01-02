// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package com.tailscale.ipn.ui.view

import android.Manifest
import android.content.Context
import android.content.pm.PackageManager
import android.net.wifi.WifiManager
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.LazyListScope
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Add
import androidx.compose.material.icons.filled.Delete
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.ListItem
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
import androidx.core.content.ContextCompat
import androidx.lifecycle.viewmodel.compose.viewModel
import com.tailscale.ipn.NetworkChangeCallback
import com.tailscale.ipn.R
import com.tailscale.ipn.ui.components.Header
import com.tailscale.ipn.ui.components.ListItemSwitch
import com.tailscale.ipn.ui.util.AndroidTVUtil
import com.tailscale.ipn.ui.util.Lists
import com.tailscale.ipn.ui.util.itemsWithDividers
import com.tailscale.ipn.ui.viewModel.WifiAutoConnectViewModel

private enum class AddTarget {
  WHITELIST,
  BLACKLIST,
}

@Suppress("DEPRECATION")
private fun currentSsid(context: Context, permissionGranted: Boolean): String? =
    if (permissionGranted)
        NetworkChangeCallback.cleanSsid(
            (context.getSystemService(Context.WIFI_SERVICE) as? WifiManager)
                ?.connectionInfo
                ?.ssid
        )
    else null

private fun LazyListScope.ssidListSection(
    titleRes: Int,
    descriptionRes: Int,
    ssids: List<String>,
    keyPrefix: String,
    onRemove: (String) -> Unit,
    onAdd: () -> Unit,
) {
  item { Lists.SectionDivider(stringResource(titleRes)) }
  item { ListItem(headlineContent = { Text(stringResource(descriptionRes)) }) }
  itemsWithDividers(ssids, key = { "${keyPrefix}_$it" }) { ssid ->
    ListItem(
        headlineContent = { Text(ssid) },
        trailingContent = {
          IconButton(onClick = { onRemove(ssid) }) {
            Icon(
                Icons.Default.Delete,
                contentDescription = stringResource(R.string.wifi_remove_network),
            )
          }
        },
    )
  }
  item {
    if (ssids.isNotEmpty()) Lists.ItemDivider()
    ListItem(
        modifier = Modifier.clickable(onClick = onAdd),
        headlineContent = { Text(stringResource(R.string.wifi_add_network)) },
        leadingContent = { Icon(Icons.Default.Add, contentDescription = null) },
    )
  }
}

@Composable
fun WifiAutoConnectView(
    backToSettings: () -> Unit,
    model: WifiAutoConnectViewModel = viewModel(),
) {
  val context = LocalContext.current
  val whitelistSsids by model.whitelistSsids.collectAsState()
  val blacklistSsids by model.blacklistSsids.collectAsState()
  val defaultOn by model.defaultOn.collectAsState()

  var addTarget by remember { mutableStateOf<AddTarget?>(null) }
  var ssidInput by remember { mutableStateOf("") }

  var locationPermissionGranted by remember {
    mutableStateOf(
        ContextCompat.checkSelfPermission(context, Manifest.permission.ACCESS_FINE_LOCATION) ==
            PackageManager.PERMISSION_GRANTED
    )
  }
  val permissionLauncher =
      rememberLauncherForActivityResult(ActivityResultContracts.RequestPermission()) { granted ->
        locationPermissionGranted = granted
      }

  Scaffold(
      topBar = {
        Header(
            titleRes = R.string.wifi_auto_connect,
            onBack = backToSettings,
            isTv = AndroidTVUtil.isAndroidTV(),
        )
      }
  ) { innerPadding ->
    LazyColumn(modifier = Modifier.padding(innerPadding)) {
      ssidListSection(
          titleRes = R.string.wifi_whitelist_title,
          descriptionRes = R.string.wifi_whitelist_description,
          ssids = whitelistSsids,
          keyPrefix = "w",
          onRemove = model::removeFromWhitelist,
          onAdd = { addTarget = AddTarget.WHITELIST },
      )
      ssidListSection(
          titleRes = R.string.wifi_blacklist_title,
          descriptionRes = R.string.wifi_blacklist_description,
          ssids = blacklistSsids,
          keyPrefix = "b",
          onRemove = model::removeFromBlacklist,
          onAdd = { addTarget = AddTarget.BLACKLIST },
      )

      item("defaultToggle") {
        Lists.SectionDivider(stringResource(R.string.wifi_unknown_networks_title))
        ListItemSwitch(
            R.string.wifi_auto_connect_default_on,
            subtitle = stringResource(R.string.wifi_auto_connect_default_on_subtitle),
            isOn = defaultOn,
            onToggle = { model.setDefaultOn(it) },
        )
      }

      if (!locationPermissionGranted) {
        item("permissionBanner") {
          ListItem(
              modifier =
                  Modifier.clickable {
                    permissionLauncher.launch(Manifest.permission.ACCESS_FINE_LOCATION)
                  },
              headlineContent = {
                Text(stringResource(R.string.wifi_location_permission_rationale))
              },
          )
        }
      }
    }
  }

  if (addTarget != null) {
    val current = currentSsid(context, locationPermissionGranted)
    val close = {
      addTarget = null
      ssidInput = ""
    }
    AlertDialog(
        onDismissRequest = close,
        title = {
          Text(
              stringResource(
                  if (addTarget == AddTarget.WHITELIST) R.string.wifi_whitelist_title
                  else R.string.wifi_blacklist_title
              )
          )
        },
        text = {
          Column {
            OutlinedTextField(
                value = ssidInput,
                onValueChange = { ssidInput = it },
                placeholder = { Text(stringResource(R.string.wifi_add_network_hint)) },
                singleLine = true,
            )
            if (current != null) {
              TextButton(onClick = { ssidInput = current }) {
                Text(stringResource(R.string.wifi_use_current_network, current))
              }
            }
          }
        },
        confirmButton = {
          TextButton(
              enabled = ssidInput.isNotBlank(),
              onClick = {
                if (addTarget == AddTarget.WHITELIST) model.addToWhitelist(ssidInput)
                else model.addToBlacklist(ssidInput)
                close()
              },
          ) {
            Text(stringResource(R.string.wifi_add_confirm))
          }
        },
        dismissButton = { TextButton(onClick = close) { Text(stringResource(R.string.cancel)) } },
    )
  }
}

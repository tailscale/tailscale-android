// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package com.tailscale.ipn.ui.view

import androidx.compose.foundation.text.KeyboardActions
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Modifier
import androidx.compose.ui.focus.FocusRequester
import androidx.compose.ui.focus.focusRequester
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.input.ImeAction
import androidx.compose.ui.text.input.KeyboardType
import com.tailscale.ipn.R
import com.tailscale.ipn.ui.util.SshTarget
import com.tailscale.ipn.ui.util.UiSettings
import com.tailscale.ipn.ui.util.openExternalUri

// Asks for the SSH user name, then hands an ssh:// link for target to the user's SSH client.
// The user name is remembered per host.
@Composable
fun SshUserDialog(target: SshTarget, onDismiss: () -> Unit) {
  val context = LocalContext.current
  var user by remember(target) { mutableStateOf(UiSettings.sshUser(target.host)) }
  val focusRequester = remember { FocusRequester() }
  val canConnect = user.isNotBlank() && !user.trim().contains(Regex("[\\s@/:]"))

  fun connect() {
    if (!canConnect) return
    UiSettings.setSshUser(target.host, user.trim())
    onDismiss()
    openExternalUri(context, target.uri(user))
  }

  AlertDialog(
      onDismissRequest = onDismiss,
      title = { Text(stringResource(R.string.open_ssh_session)) },
      text = {
        OutlinedTextField(
            modifier = Modifier.focusRequester(focusRequester),
            value = user,
            onValueChange = { user = it },
            singleLine = true,
            label = { Text(stringResource(R.string.ssh_user_name)) },
            supportingText = {
              Text(
                  if (target.port == SshTarget.DEFAULT_SSH_PORT) target.host
                  else "${target.host}:${target.port}"
              )
            },
            keyboardOptions =
                KeyboardOptions(
                    autoCorrectEnabled = false,
                    keyboardType = KeyboardType.Ascii,
                    imeAction = ImeAction.Go,
                ),
            keyboardActions = KeyboardActions(onGo = { connect() }),
        )
      },
      confirmButton = {
        TextButton(onClick = { connect() }, enabled = canConnect) {
          Text(stringResource(R.string.connect))
        }
      },
      dismissButton = { TextButton(onClick = onDismiss) { Text(stringResource(R.string.cancel)) } },
  )

  LaunchedEffect(target) { focusRequester.requestFocus() }
}

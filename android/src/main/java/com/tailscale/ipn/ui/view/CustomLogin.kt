// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package com.tailscale.ipn.ui.view

import android.net.VpnService
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.compose.foundation.background
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.text.KeyboardActions
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.material3.Button
import androidx.compose.material3.ListItem
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Text
import androidx.compose.material3.TextFieldDefaults
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.input.ImeAction
import androidx.compose.ui.text.input.KeyboardCapitalization
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.text.input.PasswordVisualTransformation
import androidx.compose.ui.text.input.VisualTransformation
import androidx.compose.ui.tooling.preview.Preview
import androidx.compose.ui.unit.dp
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import androidx.lifecycle.viewmodel.compose.viewModel
import com.tailscale.ipn.R
import com.tailscale.ipn.VpnPermissionContract
import com.tailscale.ipn.ui.components.Header
import com.tailscale.ipn.ui.dataSource.AuthKeyLoginDataSource
import com.tailscale.ipn.ui.dataSource.CustomControlURLLoginDataSource
import com.tailscale.ipn.ui.theme.AppTheme
import com.tailscale.ipn.ui.theme.listItem
import com.tailscale.ipn.ui.util.AndroidTVUtil
import com.tailscale.ipn.ui.viewModel.CustomLoginNav
import com.tailscale.ipn.ui.viewModel.LoginWithAuthKeyViewModel
import com.tailscale.ipn.ui.viewModel.LoginWithAuthKeyViewModelFactory
import com.tailscale.ipn.ui.viewModel.LoginWithCustomControlURLViewModel
import com.tailscale.ipn.ui.viewModel.LoginWithCustomControlURLViewModelFactory

data class LoginViewStrings(
    var title: String,
    var explanation: String,
    var inputTitle: String,
    var placeholder: String,
)

@Composable
fun LoginWithCustomControlURLView(
    customLoginNav: CustomLoginNav,
    dataSource: CustomControlURLLoginDataSource,
) {
  val factory = remember(dataSource) { LoginWithCustomControlURLViewModelFactory(dataSource) }
  val loginWithCustomControlURLViewModel: LoginWithCustomControlURLViewModel =
      viewModel(factory = factory)
  val error by loginWithCustomControlURLViewModel.errorDialog.collectAsStateWithLifecycle()

  val strings =
      LoginViewStrings(
          title = stringResource(id = R.string.custom_control_menu),
          explanation = stringResource(id = R.string.custom_control_menu_desc),
          inputTitle = stringResource(id = R.string.custom_control_url_title),
          placeholder = stringResource(id = R.string.custom_control_placeholder),
      )

  Scaffold(
      topBar = {
        Header(
            R.string.add_account,
            onBack = customLoginNav.backToSettings,
            isTv = AndroidTVUtil.isAndroidTV(),
        )
      }
  ) { innerPadding ->
    LoginView(
        innerPadding = innerPadding,
        strings = strings,
        onSubmitAction = {
          loginWithCustomControlURLViewModel.setControlURL(it, customLoginNav.onNavigateHome)
        },
    )
  }

  error?.let {
    ErrorDialog(type = it, action = { loginWithCustomControlURLViewModel.clearErrorDialog() })
  }
}

@Composable
fun LoginWithAuthKeyView(
    customLoginNav: CustomLoginNav,
    dataSource: AuthKeyLoginDataSource,
    onVpnPrepared: () -> Unit,
) {
  val factory = remember(dataSource) { LoginWithAuthKeyViewModelFactory(dataSource) }
  val loginWithAuthKeyViewModel: LoginWithAuthKeyViewModel = viewModel(factory = factory)
  val error by loginWithAuthKeyViewModel.errorDialog.collectAsStateWithLifecycle()
  val authKey by loginWithAuthKeyViewModel.authKey.collectAsStateWithLifecycle()
  val context = LocalContext.current
  val vpnPermissionLauncher =
      rememberLauncherForActivityResult(VpnPermissionContract()) { granted ->
        val submittedKey = loginWithAuthKeyViewModel.authKeyAwaitingVpnPermission
        loginWithAuthKeyViewModel.authKeyAwaitingVpnPermission = null
        if (granted && submittedKey != null) {
          onVpnPrepared()
          loginWithAuthKeyViewModel.setAuthKey(submittedKey, customLoginNav.onNavigateHome)
        }
      }

  val strings =
      LoginViewStrings(
          title = stringResource(id = R.string.auth_key_title),
          explanation = stringResource(id = R.string.auth_key_explanation),
          inputTitle = stringResource(id = R.string.auth_key_input_title),
          placeholder = stringResource(id = R.string.auth_key_placeholder),
      )

  Scaffold(
      topBar = {
        Header(
            R.string.add_account,
            onBack = customLoginNav.backToSettings,
            isTv = AndroidTVUtil.isAndroidTV(),
        )
      }
  ) { innerPadding ->
    LoginView(
        innerPadding = innerPadding,
        strings = strings,
        textVal = authKey,
        onTextChange = { loginWithAuthKeyViewModel.authKey.value = it },
        isPassword = true,
        onSubmitAction = { submittedKey ->
          if (loginWithAuthKeyViewModel.authKeyAwaitingVpnPermission == null) {
            val permissionIntent = if (submittedKey.isEmpty()) null else VpnService.prepare(context)
            if (permissionIntent == null) {
              loginWithAuthKeyViewModel.setAuthKey(submittedKey, customLoginNav.onNavigateHome)
            } else {
              loginWithAuthKeyViewModel.authKeyAwaitingVpnPermission = submittedKey
              vpnPermissionLauncher.launch(permissionIntent)
            }
          }
        },
    )
  }

  // Show the error overlay if need be
  error?.let { ErrorDialog(type = it, action = { loginWithAuthKeyViewModel.clearErrorDialog() }) }
}

@Composable
private fun LoginView(
    innerPadding: PaddingValues = PaddingValues(16.dp),
    strings: LoginViewStrings,
    onSubmitAction: (String) -> Unit,
) {
  var textVal by remember { mutableStateOf("") }
  LoginView(innerPadding, strings, textVal, { textVal = it }, false, onSubmitAction)
}

@Composable
private fun LoginView(
    innerPadding: PaddingValues,
    strings: LoginViewStrings,
    textVal: String,
    onTextChange: (String) -> Unit,
    isPassword: Boolean,
    onSubmitAction: (String) -> Unit,
) {
  Column(
      modifier =
          Modifier.padding(innerPadding)
              .fillMaxWidth()
              .background(MaterialTheme.colorScheme.surface)
  ) {
    ListItem(
        colors = MaterialTheme.colorScheme.listItem,
        headlineContent = { Text(text = strings.title) },
        supportingContent = { Text(text = strings.explanation) },
    )

    ListItem(
        colors = MaterialTheme.colorScheme.listItem,
        headlineContent = { Text(text = strings.inputTitle) },
        supportingContent = {
          OutlinedTextField(
              modifier = Modifier.fillMaxWidth(),
              colors =
                  TextFieldDefaults.colors(
                      focusedContainerColor = Color.Transparent,
                      unfocusedContainerColor = Color.Transparent,
                  ),
              textStyle = MaterialTheme.typography.bodyMedium,
              value = textVal,
              onValueChange = onTextChange,
              visualTransformation =
                  if (isPassword) PasswordVisualTransformation() else VisualTransformation.None,
              placeholder = {
                Text(strings.placeholder, style = MaterialTheme.typography.bodySmall)
              },
              keyboardOptions =
                  KeyboardOptions(
                      capitalization = KeyboardCapitalization.None,
                      imeAction = ImeAction.Go,
                      keyboardType = if (isPassword) KeyboardType.Password else KeyboardType.Text,
                  ),
              keyboardActions = KeyboardActions(onGo = { onSubmitAction(textVal) }),
          )
        },
    )

    ListItem(
        colors = MaterialTheme.colorScheme.listItem,
        headlineContent = {
          Box(modifier = Modifier.fillMaxWidth()) {
            Button(
                onClick = { onSubmitAction(textVal) },
                content = { Text(stringResource(id = R.string.add_account_short)) },
            )
          }
        },
    )
  }
}

@Preview(showSystemUi = true)
@Composable
private fun LoginPreview() {
  val strings =
      LoginViewStrings(
          title = stringResource(id = R.string.auth_key_title),
          explanation = stringResource(id = R.string.auth_key_explanation),
          inputTitle = stringResource(id = R.string.auth_key_input_title),
          placeholder = stringResource(id = R.string.auth_key_placeholder),
      )

  AppTheme {
    LoginView(
        strings = strings,
        onSubmitAction = {},
    )
  }
}

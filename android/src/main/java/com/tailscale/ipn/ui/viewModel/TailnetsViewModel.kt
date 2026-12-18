// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause
package com.tailscale.ipn.ui.viewModel

import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import com.tailscale.ipn.UninitializedApp
import com.tailscale.ipn.ui.dataSource.LoginActionsDataSourceImpl
import com.tailscale.ipn.ui.localapi.Client
import com.tailscale.ipn.ui.model.Ipn
import com.tailscale.ipn.ui.model.IpnLocal
import com.tailscale.ipn.ui.model.Tailnets
import kotlin.coroutines.resume
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import kotlinx.coroutines.suspendCancellableCoroutine
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive

// Drives the experimental Tailnets screen. Status refreshes while the screen
// is resumed; actions run asynchronously and report progress through status.
class TailnetsViewModel(
    private val performAction: ((String, Map<String, String>, (Result<String>) -> Unit) -> Unit)? =
        null,
    private val useSingleAccount: ((IpnLocal.LoginProfile) -> Unit)? = null,
    private val loadStatus: (((Result<Tailnets.Status>) -> Unit) -> Unit)? = null,
) : ViewModel() {
  private val client = Client(viewModelScope)

  private val _status = MutableStateFlow<Tailnets.Status?>(null)
  val status: StateFlow<Tailnets.Status?> = _status.asStateFlow()

  // An action awaiting its HTTP reply; long work continues in the backend.
  private val _pending = MutableStateFlow<String?>(null)
  val pending: StateFlow<String?> = _pending.asStateFlow()

  private val _message = MutableStateFlow<String?>(null)
  val message: StateFlow<String?> = _message.asStateFlow()

  private var polling: Job? = null
  private var refreshJob: Job? = null
  private val _loadError = MutableStateFlow<String?>(null)
  val loadError: StateFlow<String?> = _loadError.asStateFlow()

  fun startPolling() {
    if (polling?.isActive == true) return
    polling = viewModelScope.launch {
      while (isActive) {
        refresh().join()
        // Faster while something is changing, slower when idle.
        val s = _status.value
        val changing =
            s?.changingPrimary?.isNotEmpty() == true ||
                s?.profiles?.any { it.busy != null } == true ||
                s?.logins?.any { !it.finished } == true ||
                s?.vpn?.state == "starting" ||
                s?.vpn?.state == "degraded"
        delay(if (changing) 1000 else 3000)
      }
    }
  }

  fun stopPolling() {
    polling?.cancel()
    polling = null
  }

  fun refresh(): Job {
    refreshJob
        ?.takeIf { it.isActive }
        ?.let {
          return it
        }
    return viewModelScope
        .launch {
          val result =
              suspendCancellableCoroutine<Result<Tailnets.Status>> { continuation ->
                val fetch = loadStatus ?: client::tailnets
                fetch { if (continuation.isActive) continuation.resume(it) }
              }
          result
              .onSuccess {
                _status.value = it
                _loadError.value = null
              }
              .onFailure { _loadError.value = friendlyError(it) }
        }
        .also { refreshJob = it }
  }

  fun dismissMessage() {
    _message.value = null
  }

  fun action(
      name: String,
      params: Map<String, String> = emptyMap(),
      onSuccess: () -> Unit = {},
  ) {
    _pending.value = name
    val dispatch = performAction ?: client::tailnetsAction
    dispatch(name, params) { result ->
      _pending.value = null
      result
          .onSuccess {
            onSuccess()
            refresh()
          }
          .onFailure { _message.value = friendlyError(it) }
    }
  }

  fun connect(id: String) = action("connect", mapOf("profile" to id))

  fun disconnect(id: String) = action("disconnect", mapOf("profile" to id))

  fun useAccount(profile: IpnLocal.LoginProfile) {
    if (_status.value?.active != false || _pending.value != null) return
    useSingleAccount?.let {
      it(profile)
      refresh()
      return
    }
    _pending.value = "switch"
    client.editPrefs(Ipn.MaskedPrefs().apply { WantRunning = false }) { prefs ->
      prefs.fold(
          onSuccess = {
            client.switchProfile(profile) { result ->
              _pending.value = null
              result
                  .onSuccess {
                    UninitializedApp.get().startVPN()
                    refresh()
                  }
                  .onFailure {
                    _message.value = friendlyError(it)
                    refresh()
                  }
            }
          },
          onFailure = {
            _pending.value = null
            _message.value = friendlyError(it)
          },
      )
    }
  }

  fun loginPrimary() {
    if (_pending.value != null) return
    _pending.value = "login"
    LoginActionsDataSourceImpl().login(viewModelScope) { result ->
      _pending.value = null
      result.onFailure { _message.value = friendlyError(it) }
      refresh()
    }
  }

  fun addSingleAccount(controlURL: String? = null) {
    if (_status.value?.active != false || _pending.value != null) return
    _pending.value = "add-account"
    client.addProfile { result ->
      result.fold(
          onSuccess = {
            val prefs = Ipn.MaskedPrefs().apply { if (controlURL != null) ControlURL = controlURL }
            LoginActionsDataSourceImpl().login(viewModelScope, maskedPrefs = prefs) { login ->
              _pending.value = null
              login.onFailure { _message.value = friendlyError(it) }
              refresh()
            }
          },
          onFailure = {
            _pending.value = null
            _message.value = friendlyError(it)
          },
      )
    }
  }

  fun logoutPrimary() {
    if (_status.value?.active != false || _pending.value != null) return
    _pending.value = "logout"
    client.logout { result ->
      _pending.value = null
      result.onFailure { _message.value = friendlyError(it) }
      refresh()
    }
  }

  fun forgetAccount(profile: Tailnets.Profile) {
    if (profile.role != Tailnets.ROLE_SAVED || profile.savedSelection || _pending.value != null)
        return
    _pending.value = "forget"
    client.deleteProfile(profile.profile) { result ->
      _pending.value = null
      result.onFailure { _message.value = friendlyError(it) }
      refresh()
    }
  }

  fun switchAccount(id: String) = action("use-account", mapOf("profile" to id))

  fun makePrimary(id: String) = action("make-primary", mapOf("profile" to id))

  fun prefer(id: String) = action("prefer", mapOf("profile" to id))

  // controlURL null uses the primary's coordination server.
  fun addAccount(controlURL: String? = null) =
      action("add-account", controlURL?.let { mapOf("controlURL" to it) } ?: emptyMap())

  // Stops restoring an account that cannot connect, keeping it saved.
  fun removeSaved(id: String) = action("remove-saved", mapOf("profile" to id))

  fun cancelLogin(id: String) = action("cancel-login", mapOf("profile" to id))

  fun dismissLogin(id: String) = action("dismiss-login", mapOf("profile" to id))

  fun retryVPN() = action("retry-vpn")

  fun setDestinationDiagnostics(on: Boolean) =
      action("destination-diagnostics", mapOf("enabled" to on.toString()))

  fun clearEvents() = action("clear-events")

  // Persists the mode, optionally recording a profile to connect after the
  // restart, then calls onReady so the caller can restart the app.
  fun setEnabled(enabled: Boolean, connectProfile: String? = null, onReady: () -> Unit) {
    val params = mutableMapOf("enabled" to enabled.toString())
    connectProfile?.let { params["profile"] = it }
    action("enable", params, onSuccess = onReady)
  }

  fun export(includeDestinations: Boolean, onResult: (String?) -> Unit) {
    client.tailnetsExport(includeDestinations) { result ->
      result
          .onSuccess { onResult(it) }
          .onFailure {
            _message.value = friendlyError(it)
            onResult(null)
          }
    }
  }

  companion object {
    // LocalAPI errors arrive as "Request failed with status N: {"error":"..."}".
    fun friendlyError(t: Throwable): String {
      val msg = t.message ?: return "Request failed"
      val json = msg.substringAfter(": ", "").trim()
      return try {
        Json.parseToJsonElement(json).jsonObject["error"]?.jsonPrimitive?.content ?: msg
      } catch (_: Exception) {
        msg
      }
    }
  }
}

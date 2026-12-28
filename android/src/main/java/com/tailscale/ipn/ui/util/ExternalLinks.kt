// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package com.tailscale.ipn.ui.util

import android.content.ActivityNotFoundException
import android.content.Context
import android.content.Intent
import android.net.Uri
import android.widget.Toast
import com.tailscale.ipn.R
import com.tailscale.ipn.ui.model.ServiceDetails
import com.tailscale.ipn.ui.model.Tailcfg
import com.tailscale.ipn.util.TSLog
import java.net.URI

// A host (device or Tailscale Service) that can be opened in an external SSH client.
data class SshTarget(
    // MagicDNS name or IP address to connect to.
    val host: String,
    val port: Int = DEFAULT_SSH_PORT,
    // Label shown by the SSH client for the session.
    val nickname: String,
) {
  // ssh://user@host:port/#nickname. This is the form ConnectBot and other Android SSH clients
  // accept in VIEW intents. Clients need the user name to connect.
  fun uri(user: String): String {
    val h = if (host.contains(':')) "[$host]" else host
    return URI("ssh", user.trim(), h, port, "/", null, nickname).toASCIIString()
  }

  companion object {
    const val DEFAULT_SSH_PORT = 22
  }
}

private const val TAG = "ExternalLinks"

// Opens uri in whichever app handles it (Android shows its chooser if there are several).
// Shows a toast instead of crashing when no installed app can handle the link.
fun openExternalUri(context: Context, uri: String) {
  val intent =
      Intent(Intent.ACTION_VIEW, Uri.parse(uri)).apply {
        addCategory(Intent.CATEGORY_BROWSABLE)
        if (context !is android.app.Activity) addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
      }
  try {
    context.startActivity(intent)
  } catch (e: ActivityNotFoundException) {
    TSLog.w(TAG, "No app to open ${Uri.parse(uri).scheme} link: $e")
    Toast.makeText(
            context,
            context.getString(R.string.no_app_to_open_link, Uri.parse(uri).scheme ?: ""),
            Toast.LENGTH_LONG,
        )
        .show()
  }
}

// SSH target for a Tailscale Service with an "ssh" action or TCP port 22, or null.
fun ServiceDetails.sshTarget(magicDNSSuffix: String?): SshTarget? {
  val port =
      Actions.orEmpty().firstOrNull { it.Type == "ssh" }?.Port
          ?: tcpPorts.firstOrNull { it == SshTarget.DEFAULT_SSH_PORT }
          ?: return null
  val host = hostname(magicDNSSuffix) ?: primaryAddress ?: return null
  return SshTarget(host = host, port = port, nickname = label)
}

// True if the peer reports a listening TCP port in Hostinfo.Services. Only populated when
// services collection is enabled for the tailnet.
private fun Tailcfg.Node.hasTCPPort(port: Int): Boolean =
    Hostinfo.Services.orEmpty().any { it.Proto == "tcp" && it.Port == port }

// Host to use when connecting to a peer: its MagicDNS name, else its IPv4 address.
private val Tailcfg.Node.connectHost: String?
  get() = Name.trimEnd('.').ifEmpty { null } ?: primaryIPv4Address

// SSH target for a peer running Tailscale SSH (it advertises SSH host keys, the same check as
// tailcfg.Hostinfo.TailscaleSSHEnabled) or reporting TCP port 22, or null.
fun Tailcfg.Node.sshTarget(): SshTarget? {
  val sshEnabled = !Hostinfo.sshHostKeys.isNullOrEmpty() || hasTCPPort(SshTarget.DEFAULT_SSH_PORT)
  if (!sshEnabled) return null
  val host = connectHost ?: return null
  return SshTarget(host = host, nickname = displayName)
}

// URL to open a peer's web server, when it reports one in Hostinfo.Services, or null.
fun Tailcfg.Node.httpURL(): String? {
  val host = connectHost ?: return null
  return when {
    hasTCPPort(443) -> "https://$host"
    hasTCPPort(80) -> "http://$host"
    hasTCPPort(8080) -> "http://$host:8080"
    else -> null
  }
}

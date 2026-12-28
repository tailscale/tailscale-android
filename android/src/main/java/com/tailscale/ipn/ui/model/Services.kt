// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package com.tailscale.ipn.ui.model

import kotlinx.serialization.Serializable
import kotlinx.serialization.json.JsonElement

// Mirrors tailcfg.ServiceDetails, as returned by the LocalAPI "services" endpoint
// (the same data behind `tailscale service list`).
@Serializable
data class ServiceDetails(
    val Name: String = "",
    val DisplayName: String? = null,
    val Addrs: List<String>? = null,
    // tailcfg.ProtoPortRange values in their text form, e.g. "tcp:80".
    val Ports: List<String>? = null,
    val Actions: List<ServiceAction>? = null,
) {
  // Name without the "svc:" prefix, e.g. "grafana" for "svc:grafana".
  val shortName: String
    get() = Name.removePrefix(SERVICE_NAME_PREFIX)

  // Human readable label: DisplayName when set, otherwise the short name.
  val label: String
    get() = DisplayName?.takeIf { it.isNotBlank() } ?: shortName

  val primaryIPv4Address: String?
    get() = Addrs?.firstOrNull { !it.contains(':') }

  // First address, matching the IP column of `tailscale service list`.
  val primaryAddress: String?
    get() = Addrs?.firstOrNull()

  // MagicDNS hostname of the service, e.g. "grafana.tailnet-1234.ts.net".
  fun hostname(magicDNSSuffix: String?): String? {
    if (magicDNSSuffix.isNullOrBlank() || shortName.isEmpty()) return null
    return "$shortName.${magicDNSSuffix.trim('.')}"
  }

  // Action types (e.g. "http", "ssh"), inferred from well-known ports when the
  // service has no explicit actions. Mirrors serviceActionTypes in the CLI.
  val actionTypes: List<String>
    get() {
      val explicit = Actions.orEmpty().map { it.Type }.filter { it.isNotEmpty() }
      if (explicit.isNotEmpty()) return explicit.distinct()
      return tcpPorts.mapNotNull { WELL_KNOWN_PORT_ACTIONS[it] }.distinct()
    }

  // Single TCP ports listed in Ports (ranges and other protocols are skipped).
  val tcpPorts: List<Int>
    get() =
        Ports.orEmpty().mapNotNull { p ->
          val (proto, port) =
              p.split(':', limit = 2).takeIf { it.size == 2 } ?: return@mapNotNull null
          if (proto != "tcp") null else port.toIntOrNull()
        }

  // URL to open the service in a browser, or null if it has no HTTP endpoint.
  fun httpURL(magicDNSSuffix: String?): String? {
    val host =
        hostname(magicDNSSuffix)
            ?: primaryAddress?.let { if (it.contains(':')) "[$it]" else it }
            ?: return null
    val port =
        Actions.orEmpty().firstOrNull { it.Type == ACTION_HTTP }?.Port
            ?: tcpPorts.firstOrNull { WELL_KNOWN_PORT_ACTIONS[it] == ACTION_HTTP }
            ?: return null
    return when (port) {
      443 -> "https://$host"
      80 -> "http://$host"
      else -> "http://$host:$port"
    }
  }

  companion object {
    const val SERVICE_NAME_PREFIX = "svc:"
    const val ACTION_HTTP = "http"

    // Same table as wellKnownPortActions in tailscale's cmd/tailscale/cli/service.go.
    val WELL_KNOWN_PORT_ACTIONS =
        mapOf(
            22 to "ssh",
            80 to ACTION_HTTP,
            443 to ACTION_HTTP,
            1433 to "mssql",
            3306 to "mysql",
            3389 to "rdp",
            5432 to "postgresql",
            5900 to "vnc",
            6443 to "kubernetes",
            9200 to "elasticsearch",
            26257 to "cockroachdb",
            27017 to "mongodb",
        )
  }
}

// Mirrors tailcfg.ServiceAction.
@Serializable
data class ServiceAction(
    val Type: String = "",
    val Port: Int = 0,
    val DisplayName: String? = null,
    // tailcfg.ServiceActionAttribute -> raw JSON value.
    val Attributes: Map<String, JsonElement>? = null,
)

// Sorted list of services from the LocalAPI response map, ordered by name like the CLI.
fun Map<String, ServiceDetails>.sortedServices(): List<ServiceDetails> = values.sortedBy { it.Name }

// MagicDNS suffix derived from the self node's FQDN, e.g. "tailnet-1234.ts.net".
fun Netmap.NetworkMap.magicDNSSuffix(): String? =
    SelfNode.Name.trimEnd('.').substringAfter('.', missingDelimiterValue = "").ifEmpty { null }

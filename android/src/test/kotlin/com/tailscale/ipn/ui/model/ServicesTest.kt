// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package com.tailscale.ipn.ui.model

import kotlinx.serialization.json.Json
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Test

class ServicesTest {
  private val json = Json { ignoreUnknownKeys = true }

  // Shape of the LocalAPI /localapi/v0/services response.
  private val response =
      """
      {
        "svc:web": {
          "Name": "svc:web",
          "Addrs": ["100.88.201.200", "fd7a:115c:a1e0::f53b:c9c9"],
          "Ports": ["tcp:80"],
          "Actions": [
            {
              "Type": "http",
              "Port": 80,
              "Attributes": {"tailscale.com/cap/web-client-url": "https://example.com", "x": {"n": 1}}
            }
          ]
        },
        "svc:db": {
          "Name": "svc:db",
          "DisplayName": "Postgres",
          "Addrs": ["fd7a:115c:a1e0::1"],
          "Ports": ["tcp:5432", "udp:53", "tcp:8000-8100"]
        },
        "svc:app": {
          "Name": "svc:app",
          "Addrs": ["100.1.2.3"],
          "Ports": ["tcp:8443"],
          "Actions": [{"Type": "http", "Port": 8443}]
        }
      }
      """
          .trimIndent()

  private fun parse(): List<ServiceDetails> =
      json.decodeFromString<Map<String, ServiceDetails>>(response).sortedServices()

  @Test
  fun parsesAndSortsByName() {
    assertEquals(listOf("svc:app", "svc:db", "svc:web"), parse().map { it.Name })
  }

  @Test
  fun labelPrefersDisplayName() {
    val (app, db, _) = parse()
    assertEquals("app", app.label)
    assertEquals("Postgres", db.label)
  }

  @Test
  fun hostnameUsesMagicDNSSuffix() {
    val web = parse()[2]
    assertEquals("web.tail1234.ts.net", web.hostname("tail1234.ts.net."))
    assertNull(web.hostname(null))
  }

  @Test
  fun addresses() {
    val (_, db, web) = parse()
    assertEquals("100.88.201.200", web.primaryIPv4Address)
    assertNull(db.primaryIPv4Address)
    assertEquals("fd7a:115c:a1e0::1", db.primaryAddress)
  }

  @Test
  fun actionTypesExplicitOrInferredFromPorts() {
    val (app, db, web) = parse()
    assertEquals(listOf("http"), web.actionTypes)
    assertEquals(listOf("http"), app.actionTypes)
    // No explicit actions: inferred from tcp:5432; udp and ranges are ignored.
    assertEquals(listOf("postgresql"), db.actionTypes)
    assertEquals(listOf(5432), db.tcpPorts)
  }

  @Test
  fun httpURL() {
    val (app, db, web) = parse()
    assertEquals("http://web.tail1234.ts.net", web.httpURL("tail1234.ts.net"))
    assertEquals("http://app.tail1234.ts.net:8443", app.httpURL("tail1234.ts.net"))
    assertEquals("http://100.88.201.200", web.httpURL(null))
    assertNull(db.httpURL("tail1234.ts.net"))
  }
}

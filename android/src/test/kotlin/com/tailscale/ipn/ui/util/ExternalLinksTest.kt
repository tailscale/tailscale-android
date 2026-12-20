// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package com.tailscale.ipn.ui.util

import com.tailscale.ipn.ui.model.ServiceAction
import com.tailscale.ipn.ui.model.ServiceDetails
import com.tailscale.ipn.ui.model.Tailcfg
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Test

class ExternalLinksTest {
  @Test
  fun sshUri() {
    val t = SshTarget(host = "box.tail1234.ts.net", nickname = "my box")
    assertEquals("ssh://root@box.tail1234.ts.net:22/#my%20box", t.uri(" root "))
  }

  @Test
  fun sshUriIPv6AndPort() {
    val t = SshTarget(host = "fd7a:115c:a1e0::1", port = 2222, nickname = "db")
    assertEquals("ssh://greg@[fd7a:115c:a1e0::1]:2222/#db", t.uri("greg"))
  }

  @Test
  fun serviceSshTarget() {
    val byPort =
        ServiceDetails(Name = "svc:box", Addrs = listOf("100.1.2.3"), Ports = listOf("tcp:22"))
    assertEquals(
        SshTarget(host = "box.tail1234.ts.net", port = 22, nickname = "box"),
        byPort.sshTarget("tail1234.ts.net"),
    )

    val byAction =
        ServiceDetails(
            Name = "svc:git",
            DisplayName = "Git",
            Addrs = listOf("100.1.2.4"),
            Ports = listOf("tcp:2222"),
            Actions = listOf(ServiceAction(Type = "ssh", Port = 2222)),
        )
    assertEquals(
        SshTarget(host = "100.1.2.4", port = 2222, nickname = "Git"),
        byAction.sshTarget(null),
    )

    val web =
        ServiceDetails(Name = "svc:web", Addrs = listOf("100.1.2.5"), Ports = listOf("tcp:80"))
    assertNull(web.sshTarget("tail1234.ts.net"))
  }

  @Test
  fun peerSshTarget() {
    val withTailscaleSSH =
        Tailcfg.Node(
            Name = "laptop.tail1234.ts.net.",
            ComputedName = "laptop",
            Hostinfo = Tailcfg.Hostinfo(sshHostKeys = listOf("ssh-ed25519 AAAA")),
        )
    assertEquals(
        SshTarget(host = "laptop.tail1234.ts.net", nickname = "laptop"),
        withTailscaleSSH.sshTarget(),
    )

    val withPort22 =
        Tailcfg.Node(
            Name = "nas.tail1234.ts.net.",
            Hostinfo =
                Tailcfg.Hostinfo(Services = listOf(Tailcfg.Service(Proto = "tcp", Port = 22))),
        )
    assertEquals("nas.tail1234.ts.net", withPort22.sshTarget()?.host)

    assertNull(Tailcfg.Node(Name = "phone.tail1234.ts.net.").sshTarget())
  }

  @Test
  fun peerHttpURL() {
    fun node(vararg ports: Int) =
        Tailcfg.Node(
            Name = "web.tail1234.ts.net.",
            Hostinfo =
                Tailcfg.Hostinfo(
                    Services = ports.map { Tailcfg.Service(Proto = "tcp", Port = it) }
                ),
        )
    assertEquals("https://web.tail1234.ts.net", node(80, 443).httpURL())
    assertEquals("http://web.tail1234.ts.net", node(80).httpURL())
    assertEquals("http://web.tail1234.ts.net:8080", node(8080).httpURL())
    assertNull(node(22).httpURL())
  }
}

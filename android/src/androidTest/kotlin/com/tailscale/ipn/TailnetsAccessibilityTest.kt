// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause
package com.tailscale.ipn

import android.content.res.Configuration
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.runtime.*
import androidx.compose.ui.Modifier
import androidx.compose.ui.input.InputMode
import androidx.compose.ui.input.InputModeManager
import androidx.compose.ui.input.key.Key
import androidx.compose.ui.platform.LocalConfiguration
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.platform.LocalInputModeManager
import androidx.compose.ui.semantics.*
import androidx.compose.ui.test.*
import androidx.compose.ui.test.junit4.createComposeRule
import androidx.compose.ui.unit.Density
import androidx.compose.ui.unit.dp
import com.tailscale.ipn.ui.model.IpnLocal
import com.tailscale.ipn.ui.model.Tailcfg
import com.tailscale.ipn.ui.model.Tailnets
import com.tailscale.ipn.ui.theme.AppTheme
import com.tailscale.ipn.ui.view.*
import com.tailscale.ipn.ui.viewModel.TailnetsViewModel
import kotlin.math.abs
import org.junit.Assert.*
import org.junit.Rule
import org.junit.Test

// Synthetic account data only. No authentication, VPN control or phone state.
class TailnetsAccessibilityTest {
  @Composable
  private fun AccessibleUi(content: @Composable () -> Unit) {
    AppTheme { TailnetsTheme(content) }
  }

  @get:Rule val compose = createComposeRule()

  private fun profile(
      id: String,
      role: String,
      name: String = id.replaceFirstChar { it.uppercase() },
  ) =
      Tailnets.Profile(
          IpnLocal.LoginProfile(
              id,
              name,
              "fixture",
              Tailcfg.UserProfile(ID = 1, LoginName = "$id@example.test", DisplayName = name),
              NetworkProfile =
                  Tailcfg.NetworkProfile(
                      MagicDNSName = "$id.example.ts.net",
                      DomainName = "$id.example.ts.net",
                      DisplayName = name,
                  ),
              LocalUserID = "",
          ),
          role,
          "Running",
          preferred = id == "home",
      )

  private fun status() =
      Tailnets.Status(
          active = true,
          enabled = true,
          composed = true,
          primary = "home",
          preferred = "home",
          vpn = Tailnets.Vpn("forwarding", ready = true),
          profiles = listOf(profile("home", "primary"), profile("work", "attached")),
          overlaps = listOf(Tailnets.Overlap("100.64.10.0/24", listOf("home", "work"), "home")),
      )

  private fun role(role: Role) = SemanticsMatcher.expectValue(SemanticsProperties.Role, role)

  @Test
  fun conflictsAreHiddenWhenNoChoiceIsNeeded() {
    var s by mutableStateOf(status().copy(overlaps = emptyList()))
    compose.setContent { AccessibleUi { TrafficRules(s, s.profiles, true, {}) } }
    compose.onNodeWithText("Traffic rules").assertDoesNotExist()
    compose.onAllNodes(role(Role.RadioButton)).assertCountEquals(0)
    compose.runOnIdle { s = status().copy(active = false) }
    compose.onNodeWithText("Traffic rules").assertDoesNotExist()
    compose.runOnIdle { s = status().copy(composed = false) }
    compose.onNodeWithText("Traffic rules").assertDoesNotExist()
  }

  @Test
  fun switchHasLabelAndAnnouncesState() {
    var on by mutableStateOf(false)
    compose.setContent {
      AccessibleUi {
        TailnetsModeSwitch(
            "Connect multiple tailnets",
            "Connect to more than one tailnet",
            on,
            onToggle = { on = it },
        )
      }
    }
    val switch = compose.onNode(role(Role.Switch))
    switch.assertTextContains("Connect multiple tailnets").assertIsOff().performClick()
    switch.assertIsOn()
    compose.onAllNodes(role(Role.Switch)).assertCountEquals(1)
  }

  @Test
  fun preferenceIsAKeyboardOperableRadioChoiceAndHelpIsSeparate() {
    var s by mutableStateOf(status())
    lateinit var inputMode: InputModeManager
    compose.setContent {
      inputMode = LocalInputModeManager.current
      AccessibleUi {
        Column {
          TrafficRules(
              s,
              s.profiles,
              true,
              { id ->
                s =
                    s.copy(
                        preferred = id,
                        profiles = s.profiles.map { it.copy(preferred = it.profile.ID == id) },
                        overlaps = s.overlaps?.map { it.copy(selected = id) },
                    )
              },
          )
        }
      }
    }
    compose.onNode(role(Role.RadioButton) and hasText("Home")).assertIsSelected()
    val work = compose.onNode(role(Role.RadioButton) and hasText("Work"))
    compose.runOnIdle { assertTrue(inputMode.requestInputMode(InputMode.Keyboard)) }
    work.assertIsNotSelected().performSemanticsAction(SemanticsActions.RequestFocus) {
      assertTrue(it())
    }
    work.assertIsFocused()
    work.performKeyInput { pressKey(Key.Enter) }
    work.assertIsSelected()
    compose.onNodeWithText("Claimed by Home & Work · using Work").assertExists()
    compose.onNodeWithText("Applies only", substring = true).assertDoesNotExist()
    val help = compose.onNodeWithContentDescription("About overlapping routes")
    val bounds = help.getUnclippedBoundsInRoot()
    assertTrue(bounds.right - bounds.left >= 48.dp && bounds.bottom - bounds.top >= 48.dp)
    help.assertHasClickAction().performClick()
    compose.waitUntil(5000) {
      compose.onNodeWithText("Applies only", substring = true).isDisplayed()
    }
    compose.onNodeWithText("Applies only", substring = true).assertIsDisplayed()
    compose.onNodeWithText("OK").performClick()
    compose.onNodeWithText("Applies only", substring = true).assertDoesNotExist()
  }

  @Test
  fun accountActionsNameTheirTargetAndAvatarIsDecorative() {
    val s = status()
    var disconnected = false
    compose.setContent {
      AccessibleUi { ProfileRow(s.profiles[1], s, true, {}, { disconnected = true }, {}, {}) }
    }
    compose.onAllNodesWithContentDescription("Settings").assertCountEquals(0)
    compose.onNodeWithText("Work").assertExists()
    compose.onNodeWithContentDescription("Account details for Work").assertHasClickAction()
    val disconnect = compose.onNodeWithContentDescription("Disconnect Work")
    val bounds = disconnect.getUnclippedBoundsInRoot()
    assertTrue(bounds.bottom - bounds.top >= 48.dp)
    disconnect.performClick()
    compose.runOnIdle { assertTrue(disconnected) }
  }

  @Test
  fun phoneSizedRowsKeepDetailsBesideIdentityAndPrimaryActionReachable() {
    val s = status()
    var promoted = false
    compose.setContent {
      val density = LocalDensity.current
      val configuration = Configuration(LocalConfiguration.current).apply { screenWidthDp = 360 }
      CompositionLocalProvider(
          LocalDensity provides Density(density.density, 1.15f),
          LocalConfiguration provides configuration,
      ) {
        AccessibleUi {
          Column(Modifier.width(360.dp).verticalScroll(rememberScrollState())) {
            s.profiles.forEach { p ->
              ProfileRow(p, s, true, {}, {}, {}, {}, onMakePrimary = { promoted = true })
            }
          }
        }
      }
    }
    val primaryDetails = compose.onNodeWithContentDescription("Account details for Home")
    val primaryName = compose.onNodeWithText("Home")
    val detailsBounds = primaryDetails.getUnclippedBoundsInRoot()
    val nameBounds = primaryName.getUnclippedBoundsInRoot()
    assertTrue(
        "Details must stay beside the account heading",
        detailsBounds.top <= nameBounds.bottom && detailsBounds.bottom >= nameBounds.top,
    )
    val avatarBounds =
        compose
            .onNodeWithTag("tailnet-avatar-home", useUnmergedTree = true)
            .getUnclippedBoundsInRoot()
    val headingBounds =
        compose
            .onNodeWithTag("tailnet-heading-home", useUnmergedTree = true)
            .getUnclippedBoundsInRoot()
    assertTrue(
        "Avatar and account heading must share a vertical center",
        abs(
            (avatarBounds.top + avatarBounds.bottom).value -
                (headingBounds.top + headingBounds.bottom).value
        ) <= 1f,
    )
    compose.onAllNodesWithText("Details").assertCountEquals(2)
    compose.onAllNodesWithText("Make primary").assertCountEquals(1)
    compose
        .onNodeWithContentDescription("Make Work primary")
        .performScrollTo()
        .assertIsEnabled()
        .performClick()
    compose.runOnIdle { assertTrue(promoted) }
  }

  @Test
  fun thirdSavedAccountIsNotConnectedAndOffersTwoDistinctActions() {
    val s =
        status()
            .copy(
                profiles =
                    status().profiles + profile("third", "saved").copy(state = "Disconnected"),
                overlaps = emptyList(),
            )
    var connects = 0
    var switches = 0
    compose.setContent {
      AccessibleUi {
        Column(Modifier.width(360.dp).verticalScroll(rememberScrollState())) {
          VpnSummary(s, null, {})
          s.profiles.forEach { p ->
            ProfileRow(
                p,
                s,
                true,
                { connects++ },
                {},
                {},
                {},
                onMakePrimary = {},
                onSwitchAccount = { switches++ },
            )
          }
        }
      }
    }
    compose.onNodeWithText("2 connected · forwarding").assertExists()
    compose.onNodeWithText("Saved · not connected").performScrollTo().assertIsDisplayed()
    compose.onNodeWithContentDescription("Connect Third").performScrollTo().assertIsEnabled()
    compose.onNodeWithContentDescription("Make Third primary").assertDoesNotExist()
    compose
        .onNodeWithContentDescription("Switch to Third")
        .performScrollTo()
        .assertIsEnabled()
        .performClick()
    compose.runOnIdle {
      assertEquals(0, connects)
      assertEquals(1, switches)
    }
  }

  @Test
  fun multiConnectionsAndSwitchesRequireConsentNamingTheSelection() {
    val calls = mutableListOf<Pair<String, Map<String, String>>>()
    var s =
        status()
            .copy(
                available = true,
                profiles =
                    status().profiles + profile("third", "saved").copy(state = "Disconnected"),
            )
    val vm =
        TailnetsViewModel(
            performAction = { action, params, reply ->
              calls.add(action to params)
              reply(Result.success("{}"))
            },
            loadStatus = { reply -> reply(Result.success(s)) },
        )
    compose.setContent { AppTheme { TailnetsView({}, viewModel = vm) } }
    compose.onNodeWithContentDescription("Connect Third").performScrollTo().performClick()
    compose
        .onNodeWithText("Connect Third alongside Home, Work?", substring = true)
        .assertIsDisplayed()
    compose.runOnIdle { assertTrue(calls.isEmpty()) }
    compose.onNodeWithText("Cancel").performClick()
    compose.runOnIdle { assertTrue(calls.isEmpty()) }
    compose.onNodeWithContentDescription("Connect Third").performScrollTo().performClick()
    compose
        .onNode(hasText("Connect") and hasClickAction() and hasAnyAncestor(isDialog()))
        .performClick()
    compose.runOnIdle {
      assertEquals(listOf("connect"), calls.map { it.first })
      assertEquals("third", calls.single().second["profile"])
    }
    calls.clear()
    compose.onNodeWithContentDescription("Switch to Third").performScrollTo().performClick()
    compose.onNodeWithText("Switch to Third?", substring = true).assertIsDisplayed()
    compose.runOnIdle { assertTrue(calls.isEmpty()) }
    compose.onNodeWithText("Cancel").performClick()
    compose.onNodeWithText("Add account").performScrollTo().performClick()
    compose
        .onNodeWithText(
            "Sign in to another account and connect it alongside Home, Work?",
            substring = true,
        )
        .assertIsDisplayed()
    compose.runOnIdle { assertTrue(calls.isEmpty()) }
    compose.onNodeWithText("Cancel").performClick()
    // The first additional tailnet needs the same consent, not only a third.
    s =
        status()
            .copy(
                available = true,
                profiles =
                    listOf(
                        profile("home", "primary"),
                        profile("work", "saved").copy(state = "Disconnected"),
                    ),
            )
    compose.runOnIdle { vm.refresh() }
    compose.onNodeWithContentDescription("Connect Work").performScrollTo().performClick()
    compose.onNodeWithText("Connect Work alongside Home?", substring = true).assertIsDisplayed()
    compose.runOnIdle { assertTrue(calls.isEmpty()) }
    compose.onNodeWithText("Cancel").performClick()
    vm.stopPolling()
  }

  @Test
  fun ordinaryAccountSwitchDoesNotShowMultiTailnetConsent() {
    val s =
        status()
            .copy(
                available = true,
                active = false,
                enabled = false,
                profiles =
                    listOf(
                        profile("home", "primary"),
                        profile("work", "saved").copy(state = "Disconnected"),
                    ),
            )
    var switched = false
    val vm =
        TailnetsViewModel(
            useSingleAccount = { switched = true },
            loadStatus = { it(Result.success(s)) },
        )
    compose.setContent { AppTheme { TailnetsView({}, viewModel = vm) } }
    compose
        .onNodeWithContentDescription("Use Work as the current account")
        .performScrollTo()
        .performClick()
    compose.runOnIdle { assertTrue(switched) }
    compose.onNodeWithText("Cancel").assertDoesNotExist()
    vm.stopPolling()
  }

  @Test
  fun settingsAvatarHasANameIndependentOfItsImage() {
    val home = status().profiles.first().profile
    compose.setContent {
      AccessibleUi { Avatar(home, isTv = false, action = {}, actionDescription = "Settings") }
    }
    compose.onAllNodesWithContentDescription("Settings").assertCountEquals(1)
    compose.onNodeWithContentDescription("Settings").assertHasClickAction()
  }

  @Test
  fun longNamesAndDoubleTextSizeKeepControlsReachable() {
    val s =
        status()
            .copy(
                profiles =
                    listOf(
                        profile(
                            "home",
                            "primary",
                            "Personal devices and home automation for the whole household",
                        ),
                        profile("work", "attached"),
                    )
            )
    compose.setContent {
      val density = LocalDensity.current
      val configuration = Configuration(LocalConfiguration.current).apply { screenWidthDp = 360 }
      CompositionLocalProvider(
          LocalDensity provides Density(density.density, 2f),
          LocalConfiguration provides configuration,
      ) {
        AccessibleUi {
          Column(Modifier.width(360.dp).verticalScroll(rememberScrollState())) {
            s.profiles.forEach { ProfileRow(it, s, true, {}, {}, {}, {}, onMakePrimary = {}) }
            TrafficRules(s, s.profiles, true, {})
          }
        }
      }
    }
    val avatar =
        compose
            .onNodeWithTag("tailnet-avatar-home", useUnmergedTree = true)
            .getUnclippedBoundsInRoot()
    val heading =
        compose
            .onNodeWithTag("tailnet-heading-home", useUnmergedTree = true)
            .getUnclippedBoundsInRoot()
    assertTrue(
        "Avatar must stay beside the first heading line at large text",
        avatar.top >= heading.top && avatar.top < heading.top + 36.dp,
    )
    compose
        .onNodeWithContentDescription(
            "Account details for Personal devices and home automation for the whole household"
        )
        .performScrollTo()
        .assertIsDisplayed()
    compose.onNodeWithContentDescription("Disconnect Work").performScrollTo().assertIsDisplayed()
    compose
        .onNodeWithContentDescription("Make Work primary")
        .performScrollTo()
        .assertIsDisplayed()
        .assertIsEnabled()
    compose.onNode(role(Role.RadioButton) and hasText("Work")).performScrollTo().assertIsDisplayed()
    compose
        .onNodeWithContentDescription("About overlapping routes")
        .performScrollTo()
        .assertIsDisplayed()
  }

  @Test
  fun advancedSignInRequiresSingleMode() {
    var active by mutableStateOf(true)
    var custom = false
    val customLabel =
        androidx.test.platform.app.InstrumentationRegistry.getInstrumentation()
            .targetContext
            .getString(R.string.custom_control_menu)
    compose.setContent {
      AccessibleUi { TailnetsSignInMenu(active, true, { active = false }, { custom = true }, {}) }
    }
    compose.onNodeWithContentDescription("Sign-in options").performClick()
    compose.onNodeWithText(customLabel).assertIsNotEnabled()
    compose.onNodeWithText("Use one tailnet at a time").performClick()
    compose.onNodeWithContentDescription("Sign-in options").performClick()
    compose.onNodeWithText(customLabel).assertIsEnabled().performClick()
    compose.runOnIdle { assertTrue(custom) }
  }

  @Test
  fun vpnSummaryCountsUsableAccountsAndRequiresReadiness() {
    var s by
        mutableStateOf(
            status().let {
              it.copy(
                  profiles = it.profiles.map { p -> p.copy(quarantined = p.profile.ID == "work") }
              )
            }
        )
    compose.setContent { AccessibleUi { VpnSummary(s, null, {}) } }
    compose.onNodeWithText("1 connected · forwarding").assertExists()
    compose.runOnIdle { s = s.copy(vpn = s.vpn.copy(ready = false)) }
    compose.onNodeWithText("VPN not ready").assertExists()
    compose.onNodeWithText("1 connected · forwarding").assertDoesNotExist()
  }
}

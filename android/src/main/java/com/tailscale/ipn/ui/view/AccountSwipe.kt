// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package com.tailscale.ipn.ui.view

import android.widget.Toast
import androidx.compose.animation.core.Animatable
import androidx.compose.animation.core.Spring
import androidx.compose.animation.core.spring
import androidx.compose.foundation.gestures.detectVerticalDragGestures
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.rememberUpdatedState
import androidx.compose.runtime.setValue
import androidx.compose.ui.Modifier
import androidx.compose.ui.MotionDurationScale
import androidx.compose.ui.graphics.graphicsLayer
import androidx.compose.ui.input.pointer.pointerInput
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalResources
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.CustomAccessibilityAction
import androidx.compose.ui.semantics.clearAndSetSemantics
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.customActions
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.unit.dp
import com.tailscale.ipn.R
import com.tailscale.ipn.ui.model.IpnLocal.LoginProfile
import com.tailscale.ipn.ui.util.AndroidTVUtil.isAndroidTV
import com.tailscale.ipn.ui.viewModel.MainViewModel
import kotlin.math.abs
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.launch

internal fun List<LoginProfile>.adjacentProfile(currentId: String, next: Boolean): LoginProfile? {
  val index = indexOfFirst { it.ID == currentId }
  if (size < 2 || index < 0) return null
  val offset = if (next) 1 else size - 1
  return get((index + offset) % size)
}

// Well past halfway, because a stray touch that switches accounts also reconnects the VPN.
private const val SWITCH_THRESHOLD = 2f / 3f

// Holding back the last stretch leaves something to settle after the finger lifts.
private const val DRAG_LIMIT = 0.8f

// A spring instead of snapTo, so a flick lasting a few frames is still visible.
private val followSpec = spring<Float>(stiffness = Spring.StiffnessMedium)

private val settleSpec = spring<Float>(stiffness = Spring.StiffnessLow)

// Offsets and distances are fractions of the avatar height; negative is up, to the next account.
internal class AccountSwipeState(initial: LoginProfile) {
  var resting by mutableStateOf(initial)
    private set

  private val animatable = Animatable(0f)
  val offset: Float
    get() = animatable.value.coerceIn(-1f, 1f)

  private var direction = -1f

  suspend fun follow(distance: Float) {
    if (currentCoroutineContext()[MotionDurationScale]?.scaleFactor == 0f) return
    animatable.animateTo(distance.coerceIn(-DRAG_LIMIT, DRAG_LIMIT), followSpec)
  }

  fun setDirection(next: Boolean) {
    direction = if (next) -1f else 1f
  }

  suspend fun settleOn(profile: LoginProfile) {
    // Dropping the drag velocity keeps a fast flick from finishing in a few frames.
    if (profile.ID != resting.ID) {
      animatable.animateTo(direction, settleSpec, initialVelocity = 0f)
      resting = profile
      animatable.snapTo(0f)
      // If the switch fails from here, the old account comes back the way it left.
      direction = -direction
    } else {
      animatable.animateTo(0f, settleSpec, initialVelocity = 0f)
    }
  }
}

internal fun swipeSelection(distance: Float): Boolean? =
    if (abs(distance) < SWITCH_THRESHOLD) null else distance < 0

internal fun incomingOffset(offset: Float): Float = if (offset < 0) offset + 1f else offset - 1f

internal class AccountSwipeDrag(
    private val scope: CoroutineScope,
    private val state: AccountSwipeState,
    private val shown: () -> LoginProfile,
    private val select: (next: Boolean) -> Unit,
) {
  private var distance = 0f

  fun start() {
    distance = 0f
  }

  fun by(delta: Float) {
    distance += delta
    val target = distance
    move { state.follow(target) }
  }

  fun end() {
    swipeSelection(distance)?.let(select)
    // Needed even after selecting: a switch that fails before the next frame never recomposes.
    release()
  }

  fun release() = move { state.settleOn(shown()) }

  // Checked inside the coroutine: cancelling a running transition would leave it stuck.
  private fun move(block: suspend () -> Unit) {
    scope.launch { if (state.resting.ID == shown().ID) block() }
  }
}

@Composable
internal fun AccountAvatar(
    viewModel: MainViewModel,
    user: LoginProfile,
    size: Int,
    action: () -> Unit,
) {
  val switchingTo by viewModel.switchingTo.collectAsState()
  val shown = switchingTo ?: user
  val isTv = isAndroidTV()
  if (isTv) {
    Avatar(profile = user, size = size, isTv = true, action = action, isFocusable = true)
    return
  }

  val profiles by viewModel.loginProfiles.collectAsState()
  val state = remember { AccountSwipeState(shown) }
  val target by rememberUpdatedState(shown)
  val resting = if (state.resting.ID == shown.ID) shown else state.resting
  val next = profiles?.adjacentProfile(shown.ID, true)
  val previous = profiles?.adjacentProfile(shown.ID, false)

  // Losing the neighbors removes the gesture and its scope, so it cannot settle its own drag.
  LaunchedEffect(shown.ID, next == null) { state.settleOn(target) }

  Avatar(
      profile = shown,
      modifier =
          if (next == null || previous == null) Modifier
          else Modifier.accountSwipe(viewModel, state, shown, next, previous, size),
      size = size,
      isTv = false,
      action = action,
      isFocusable = true,
  ) {
    // Neighbors stay composed so their pictures are loaded before a swipe reveals them.
    for (profile in listOfNotNull(resting, shown, next, previous).distinctBy { it.ID }) {
      key(profile.ID) {
        val isResting = profile.ID == resting.ID
        AvatarImage(
            profile = profile,
            size = size,
            isTv = false,
            modifier =
                Modifier.graphicsLayer {
                      val offset = state.offset
                      val incoming =
                          if (shown.ID != resting.ID) shown else if (offset < 0) next else previous
                      translationY =
                          this.size.height * if (isResting) offset else incomingOffset(offset)
                      alpha = if (isResting || profile.ID == incoming?.ID) 1f else 0f
                    }
                    .then(if (isResting) Modifier else Modifier.clearAndSetSemantics {}),
        )
      }
    }
  }
}

@Composable
private fun Modifier.accountSwipe(
    viewModel: MainViewModel,
    state: AccountSwipeState,
    shown: LoginProfile,
    next: LoginProfile,
    previous: LoginProfile,
    size: Int,
): Modifier {
  val context = LocalContext.current
  val resources = LocalResources.current
  val scope = rememberCoroutineScope()
  val settings = stringResource(R.string.settings_title)
  val nextLabel = stringResource(R.string.next_account)
  val previousLabel = stringResource(R.string.previous_account)

  fun switchTo(profile: LoginProfile, isNext: Boolean): Boolean {
    if (state.resting.ID != shown.ID) return false
    val started =
        viewModel.switchProfile(profile) { success ->
          val message =
              if (success)
                  resources.getString(R.string.switched_account, profile.UserProfile.LoginName)
              else resources.getString(R.string.switch_user_failed)
          Toast.makeText(context, message, Toast.LENGTH_SHORT).show()
        }
    if (started) state.setDirection(isNext)
    return started
  }

  val currentShown by rememberUpdatedState(shown)
  val select by rememberUpdatedState { isNext: Boolean ->
    switchTo(if (isNext) next else previous, isNext)
  }

  return this.semantics {
        contentDescription = settings
        customActions =
            listOf(
                CustomAccessibilityAction(nextLabel) { switchTo(next, true) },
                CustomAccessibilityAction(previousLabel) { switchTo(previous, false) },
            )
      }
      .pointerInput(state) {
        val height = size.dp.toPx()
        val drag = AccountSwipeDrag(scope, state, { currentShown }, { select(it) })
        try {
          detectVerticalDragGestures(
              onDragStart = { drag.start() },
              onVerticalDrag = { _, delta -> drag.by(delta / height) },
              onDragCancel = { drag.release() },
              onDragEnd = { drag.end() },
          )
        } finally {
          drag.release()
        }
      }
}

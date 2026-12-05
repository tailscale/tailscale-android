# Experimental simultaneous tailnets on Android

This prototype uses Android's single VpnService interface. A gVisor gateway
terminates app TCP and UDP flows and dispatches new connections through the
core ProfileNetwork. Each saved profile has its own encrypted engine, control
map, DNS resolver and restricted state writer. No Linux TUN, routing table,
iptables or system DNS coordinator is used.

Normal builds exclude the integration: the Go code needs the
`ts_android_multi_profile` tag and the Tailnets screen needs the
`experimentalMultiProfile` Gradle property. Experimental builds also require a
persistent runtime opt-in. Their debug package is
`com.tailscale.ipn.multitailnet`, with separate storage from the official app.
Accounts already saved in this test app can be connected directly, and new ones
can be added from the Tailnets screen. Credentials are never copied out of
another app or exported.

## Build

Use Go matching go.mod (1.27.4), JDK 21, Android SDK, NDK and the upstream Gradle
wrapper. This checkout started at official Android commit b236f8e. Its go.mod
keeps the published core pin, so ordinary builds do not depend on a local
checkout and exclude the experimental code. The experimental build needs an
unpublished core with the ProfileNetwork, VPN gateway and onboarding APIs; do
not mix an older AAR with this Kotlin source.

Install SDK platforms `android-36` (gomobile needs an integer API directory) and
`android-37.0` (Gradle compile SDK), build tools 36.0.0 and an NDK. NDK
27.1.12297006 is supported by the build command. With the SDK in place:

```sh
export ANDROID_HOME="$HOME/Android/Sdk"
bash scripts/build-multitailnet.sh /path/to/experimental/tailscale
```

The script builds gomobile from a temporary copy of the Go module that replaces
tailscale.com with the given core; it never edits go.mod or go.sum. It vets the
tagged package first, so a core missing an API the app uses fails with a
compiler error rather than a revision check. It generates JNI bindings, builds
arm64-v8a and x86_64, and writes `artifacts/tailscale-multitailnet-debug.apk`
and `artifacts/multitailnet-build.txt` with both source revisions and the APK
hash. The version stamp names the core revision actually used. A core with
uncommitted changes is refused unless `ALLOW_DIRTY_CORE=1`, and the manifest
then marks it dirty, for either checkout. It uses
stock Go with `not_tailscale_go`; it does not install or launch anything. On Nix,
`nix develop` provides Make/JDK and other build utilities, but pass your SDK path
explicitly. The script invokes shell scripts through bash to support systems
without `/bin/bash`.

## Use

1. Install the debug APK separately. Android allows only one active VPN service;
   another VPN, including the official Tailscale app, cannot run alongside it.
2. Log in with your primary account (for example personal) and connect.
3. Open Settings, then Tailnets. In experimental builds this replaces the old
   Accounts switcher; its subtitle is "Manage your accounts and tailnets". Turn on "Connect multiple tailnets". The app restarts
   itself and reconnects the VPN; no force stop is needed.
4. Connect or disconnect saved accounts from their rows. "Add account" signs a
   new account in through its own runtime while the primary stays connected;
   the sign-in page opens in a custom tab and the app returns once the account
   is connected. New accounts use the primary's coordination server; when that
   is a custom server, the app also offers Tailscale's. Disconnecting keeps the
   account saved. An account whose sign-in expired cannot sign in again inside
   this mode: turn the mode off, use that account, open its details to sign in
   again, and turn the mode back on. In single-tailnet mode, switching and adding
   accounts retain the ordinary app flow without the extra multi-tailnet
   confirmation.
5. Traffic rules list IP routes claimed by more than one connected tailnet.
   Only then can you choose which tailnet wins those addresses. The preference
   does not change default DNS ownership: the primary keeps its default DNS
   policy. The section is hidden without overlaps. Radio controls identify the
   selected network; the help button explains the scope and DNS caveat.

The VPN engine mode is chosen when the backend is created: the normal engine
reads the VPN interface directly, while this mode runs the primary on a fake
TUN behind the gateway. Switching modes therefore restarts the app process.
The restart is explicit, keeps saved selections and resumes the VPN if it was
running. The confirmation names the accounts that reconnect afterwards and
refuses to restart while an exit node, advertised routes or disabled Tailscale
DNS would pause traffic. The VPN is down while the process restarts; unless
Android's Always-on VPN blocks connections without a VPN, apps can use the
regular network during that window. Connecting, disconnecting and adding accounts do not restart anything.
To change primary, choose "Make primary" on a connected account and confirm.
Multi-tailnet mode and VpnService stay enabled. The gateway closes existing
flows, blocks forwarding while the engines reconnect, and restores the selected
accounts and IP overlap preference. Default DNS and Taildrop sending follow the
new primary. The selection is saved under the new primary before identity
selection, so a process restart restores its complete membership. Concurrent
account/sign-in operations must finish first. A failed change leaves traffic
blocked with a Retry action; it never reports successful forwarding before the
new composition is ready.

The selected primary owns default DNS, including any configured filtering resolvers. Other
split zones, search domains and MagicDNS come from current control metadata.
There is no manual domain list and no work-to-personal/public DNS retry. Android
has one DNS endpoint and global search list. The VPN sends DNS to the composed
resolver, which removes answers that would route to the wrong identity under
current IP preference. Additional records and unsupported address-hint records
are omitted. Cached addresses and existing connections cannot carry a DNS
identity, so overlapping addresses cannot both be reachable simultaneously.

Only client TCP/UDP to peers and accepted subnet routes are supported. ICMP,
unsolicited inbound connections, being an exit/subnet router, using exit nodes,
and turning off Tailscale DNS are unsupported. Unsupported preferences retain a
capture-all VPN and reject new flows; active flows are canceled. Failed service
socket protection/binding fails the experimental transport rather than sending
it into the VPN. Interface addresses 192.0.0.8 and fd00:7a11:5ca1:e000::1 are
transport-only; accepted routes overlapping them are rejected. The gateway
bounds concurrent flows to 256. Android Private DNS, application DoH, app VPN
exclusions, captive portals and OEM background restrictions retain their normal
platform limits; this is not an encrypted-DNS interception/filtering product.

Taildrop receiving uses an account-specific subfolder for every connected
account, including the primary. Its key combines the local profile ID and
creation identity; legacy profiles without a creation timestamp use a hash of
their stable saved identity. Short IDs alone can be reused after deletion and
must not adopt another login's retained files. The adapter stays bound to the
same login when it changes role. Files in older unattributed root, ID-only or
login-named folders stay there and are not automatically adopted or moved.
Partial transfers use exact filenames, and rename/delete operations remain
inside the account's folder. Without a folder grant, transfers fail promptly;
without a platform storage factory, receiving is unavailable. Sending uses the
primary account only.

The global UI connection switch represents the primary. Other tailnets run only
while the VPN service runs, the primary wants to run and is not waiting for
login. Stopping the VPN, revoking its permission or turning Tailscale off closes
the other tailnets' engines, gateway, peer API and Taildrop receiving, and
cancels unfinished logins; their saved selection and preference are kept and
restored when the VPN starts again. A restore or Connect that finishes after a
stop is discarded.

The Tailnets screen shows each account's state, the VPN's readiness and the
reason when traffic is paused. "Forwarding" requires a running VPN service, an
interface Android established for the current configuration, and a device that
accepts the gateway's packets; an account engine being Running is not enough.
The VPN reports degraded when Android has not established the interface, the
configuration could not be applied, or every write has failed for five
seconds. Retry refuses when the VPN service is off or the interface closed
permanently, and otherwise re-sends the configuration so Android establishes a
new interface. A failed restore blocks VPN traffic and backs off; accounts in
the saved selection can then be left out of it ("Don't reconnect") without
deleting them. Each primary has its own saved selection. Switching underlying networks rebinds all attached
transports through Android protection.

Account actions and details live on the same screen; each row has an explicit
options button. Actions move below account metadata at larger text sizes or
on narrow screens. The page's sign-in menu retains custom-server and auth-key
entry points in single-tailnet mode. The legacy switcher is
unavailable in experimental builds. Primary sign-out and reauthentication are
available in single-tailnet mode. Saved, detached accounts can be removed from
the device without deleting a tailnet. Status uses cached control metadata,
checks storage access asynchronously, and shows an initial failure with Retry
instead of waiting indefinitely. A failed refresh marks retained status as
possibly out of date. Folder availability in details can lag by 30 seconds;
file operations independently verify access.

The mode switch has a spoken label and state. Preference rows form a selectable
radio group, and account actions name their target. Help and account buttons
have at least 48 dp layout targets. Status text has light and dark palettes;
state is always written out, not conveyed by color alone.

## Diagnostics

Diagnostics and debugging on the Tailnets screen show:

- The VPN interface addresses 192.0.0.8 and fd00:7a11:5ca1:e000::1. They carry
  traffic between apps and the gateway only. Android screens such as Wireless
  debugging may display 192.0.0.8 as the device address; ADB still listens on
  the Wi-Fi address listed under the physical networks. The app does not change
  Android's address selection.
- Physical networks with their addresses, and each tailnet's own addresses.
- Gateway counters (flows, dial failures, rejected flows, device write and read
  errors with the last error) and DNS counters, without names or destinations.
  "Record failed destinations" keeps the last 32 unreachable destinations in
  memory only, until it is turned off. Exports leave them out unless you choose
  to include them when exporting.
- Whether the app is a debug build, Android USB and wireless debugging, and
  whether a Java debugger is attached. These are independent.
- Recent events: mode changes, profile state transitions, logins, default DNS
  owner, route and search-domain counts, VPN service start/stop and underlying
  network handovers. Events are kept in memory and in app-private storage
  (`multitailnet-events-v2.jsonl`, at most two 256 KiB files, also when
  rotation fails), so handover history survives logcat rotation and restarts.
  Repeated identical events within a minute are counted, not duplicated. Events
  name accounts only by local profile ID, which the screen maps to names, and
  causes are scrubbed of URLs, email addresses, IP addresses and DNS names. They
  carry no keys, auth URLs, queried names or destinations. History is kept
  until "Clear events" or until the mode is turned off; the older
  `multitailnet-events.jsonl`, which could name accounts, is deleted on start.
  "Export diagnostics" saves a text report, with the same pseudonymous labels,
  to a location you choose.

Debug builds also offer "Keep screen on while Tailscale is visible". It sets
`FLAG_KEEP_SCREEN_ON` on the app window only while the activity is started and
clears it when the setting is off or the app leaves the foreground. It holds no
wake lock and changes no device setting. Android's Developer options "Stay
awake" only applies while charging.

## Verification

Core regression coverage uses isolated controls, saved synthetic profiles,
DERP and encrypted engines. TestVPNGateway drives the TUN packet contract from a
synthetic kernel stack and covers v4/v6 TCP/UDP, preference, DNS conflicts and
unsupported-mode rejection. The lifecycle tests replay Android interface
replacement (EBADFD reported as os.ErrClosed on the old descriptor), persistent
read failure and permanent closure. TestProfileNetworkInteractiveLogin adds an
account through a synthetic control requiring interactive auth.

`TestVPNGatewayPeerIsolation` uses independent encrypted peers to check that
neither tailnet can transit the app's engines into the other. It checks IPv4
and IPv6 TCP/UDP, conflicting node addresses and distinct subnet routes,
preference changes, reconnect and gateway stop. Local synthetic VPN traffic
can reach both tailnets, while node-local Peer API retains its authorization.
This fixture does not exercise Android VpnService revocation.

Run the focused core suite:

```sh
go test -race ./tsnet -run '^Test(VPNGateway|Network|ProfileNetwork)'
go test ./ipn/ipnlocal -run '^TestProfile'
```

The Android Go test binary can run on an x86_64 emulator without credentials.
Build it against the core with a temporary module file:

```sh
tmp=$(mktemp -d); cp go.mod go.sum "$tmp"
go mod edit -modfile="$tmp/go.mod" -replace=tailscale.com=/path/to/experimental/tailscale
GOOS=android GOARCH=amd64 CGO_ENABLED=1 \
  CC="$ANDROID_HOME/ndk/27.1.12297006/toolchains/llvm/prebuilt/linux-x86_64/bin/x86_64-linux-android26-clang" \
  go test -c -modfile="$tmp/go.mod" -tags 'ts_android_multi_profile ts_omit_cachenetmap' \
  -o /tmp/multitailnet.test ./libtailscale
adb -s EMULATOR push /tmp/multitailnet.test /data/local/tmp/multitailnet.test
adb -s EMULATOR shell 'TMPDIR=/data/local/tmp /data/local/tmp/multitailnet.test -test.v'
```

The coordinator tests use a fake composition, gateway and VPN device. They
cover teardown on VPN stop, revoke and WantRunning off, restore on reconnect, a
late restore or Connect after a stop, failed restores, readiness states,
multiTUN's silent drops while down, retry, and diagnostics scrubbing and bounds.
They do not exercise encrypted engines; the core isolation fixture covers that
boundary separately. Quarantined accounts retain their claims and show their
core error on the account row, rather than appearing connected. Overlap rows
report when the selected tailnet varies within a prefix. The race detector does
not support android/amd64.

These fixtures and an APK launch smoke test do not establish end-to-end Android
VPN correctness. Real VpnService packet forwarding, protected secondary sockets,
network handover, suspend/restart, DNS filtering with real Android resolver
behavior and simultaneous authenticated profiles still require device testing.
Do not treat a successful build as that verification.

## Release scope

The opt-in and separate debug package remain until the supported Android
behavior has release evidence. Production readiness requires real-device
coverage for primary changes in both directions, VPN stop/revoke during a
change, Always-on VPN and lockdown, Wi-Fi/cellular handover and suspend/resume,
interactive sign-in interruption and expired accounts, SAF grant changes during
transfers, and TalkBack/focus behavior across supported text sizes. Device
screenshots must use the same logical width and text scale as the layouts they
represent. Synthetic fixtures and encrypted core tests complement these checks;
they do not replace Android lifecycle and storage-provider verification.

In simultaneous mode, received Taildrop files use each account's stable
`Tailscale <profile ID>-<creation identity>` subfolder, including the primary, so changing roles
does not expose another account's partial transfers. Existing files in the old
shared receive root stay there; they are not moved automatically. Ordinary
single-tailnet builds retain their existing receive-folder behavior.

## Saved accounts and connection selections

Saving an account never connects it automatically. With A and B selected, a
third saved account C stays disconnected. On C, "Connect" adds it alongside
A+B; "Switch to account" leaves the current selection and restores C's own
explicit selection, or C alone if it has none. Switching back to A restores
A+B and their conflict preference, without attaching C. "Make primary" applies
only to an already connected account and preserves the current selection.
These are distinct operations. Neither operation enables every saved account.

With simultaneous mode enabled, connecting a saved tailnet or adding a new one
first asks which accounts will be selected together. Switching accounts and
changing primary also require confirmation. Canceling performs no network
action. These extra connection/account-selection confirmations are not shown
in ordinary single-tailnet mode; its existing switching flow is retained.

A saved-account switch remains available as recovery while the current VPN is
stopped, needs sign-in, or cannot restore. It preserves the stopped/running
intent and does not turn an intentionally stopped VPN on. The target account's
saved networking preferences are checked before disturbing the current
selection. Unsupported settings or missing sign-in are rejected in place; use
single-tailnet mode to manage those settings. A running VPN retains protected
teardown before identity changes.

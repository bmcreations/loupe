# Agent pill: motion, size changes and haptics

Status: proposed for the owner's review on 2026-12-04. Applies to the Lens pill
(see `2026-12-04-agent-edit-pill-design.md`): the viewer pill in loupe's web client
and in the Handset app, and the in-app pill in liveswap's loaders. Colours, radius and copy are unchanged.

## States and transitions

Viewer pill states: `driving`, `waiting`, `editing`, `updated`, `failed`, hidden.
In-app pill states: `working`, `done`, `error`, hidden (unchanged).

| From | To | Trigger |
|---|---|---|
| hidden | driving / waiting | claim appears |
| driving | editing | a transaction opens on the target |
| editing | updated | transaction closes `done` |
| editing | failed | transaction closes `error` or expires |
| updated / failed | driving | after the dwell (1.5 s / 3 s) if the claim is still held |
| any | hidden | claim released, and no transaction in its 5 s readable window |
| driving | waiting | claim goes idle |
| waiting | driving | agent acts again |

`editing` reads "Claude is editing" in the viewer (shorter than the in-app text so
the pill stays narrow at the top of a phone-width frame); `updated` reads
"Updated in 0.3 s" (the transaction's `detail`); `failed` reads "Edit failed".
The viewer reads transactions through `GET /api/transactions` (PR #207), so this
state needs that route. On a loupe without it, the viewer pill stays on
driving / waiting.

## Tokens

Keep these in one block per renderer, beside the colour tokens.

| Token | Value |
|---|---|
| `appear` | 280 ms spring, from y -8 px (down into place), scale 0.92, opacity 0 |
| `disappear` | 160 ms ease-in, to scale 0.96, opacity 0, y -4 px (up and out) |
| `morph` | 320 ms spring, response 0.32, damping 0.82 (CSS: `cubic-bezier(0.34, 1.3, 0.64, 1)`) |
| `textOut` | 90 ms ease-in, opacity 1 to 0, y 0 to -3 px |
| `textIn` | 140 ms ease-out, starts 60 ms after `textOut`, opacity 0 to 1, y +3 px to 0 |
| `iconSwap` | 180 ms spring, scale 0.6 to 1 with about 8% overshoot |
| `pop` | 240 ms, scale 1, 1.06, 1 (peak at 40%) |
| `nudge` | 260 ms, y 0, -3 px, 0, then 0, -1.5 px, 0 (two small bounces) |
| `dwellUpdated` | 1500 ms |
| `dwellFailed` | 3000 ms |

### Position in the viewer

The viewer pill is centred at the top of the device's frame box, under the
island or status bar. The frame API has no safe-area field, so `web/control.js`
(`pillTop`) derives the offset from the frame's top edge:

- A frameless, zoomed or turned view: 12 px.
- A framed, upright device with a declared cutout (the derived Android frame):
  the cutout path's bottom edge, plus 8 px.
- A framed, upright device without one (a skin, an iPhone simulator): a share
  of the display's width, 36/411 on Android (status bar and punch hole of a Pixel
  7a) and 59/393 on iOS (an iPhone 15 Pro's safe area), plus 8 px. These are
  chosen figures; check them against a device.

The clipboard offer and the record banner sit over the top of the device, under
the top bar. When one is shown, the pill moves below it plus 8 px
(`pillBelow`), and goes back when it hides. The Take over icon's 44 px tap area
reaches 4 px past the pill, and `web/livecheck.js` fails a layout where that area
touches the top bar, the immersive handle or either banner.

## Size changes

- The pill is one capsule. A state change never swaps the element: it animates the
  same one, so width and content change in place.
- Width: measure the next content's natural width, then animate the capsule width
  from the current width to it with `morph`. Height never changes (icon 16, line
  height fixed). The pill stays centred on its anchor, so it grows and shrinks from
  its middle. Set `overflow: hidden` on the capsule while it animates so text never
  spills over the edge.
- Content: current text runs `textOut` while the width starts moving, the new text
  runs `textIn`. The icon runs `iconSwap` at the same time as `textIn`. The two never
  show at once, so there is no overlap to read as a glitch.
- Take over icon (viewer): an icon-only 28 px circle with a 16 px hand, named by
  `aria-label` and `title`, not by a word. It fades in at the right of the label
  inside the same width animation, opacity 0 to 1 over 140 ms, and leaves the
  same way. The pill's measured width includes it, so the morph ends where the
  layout does. It never moves the label.
- Clamp the width to the frame width minus 32 px. Past that, the text truncates
  with an ellipsis, never wraps.
- A state change that lands mid-animation retargets from the current values. It does
  not queue and does not restart from zero. Changes arriving within 120 ms of each
  other collapse into the last one.

## Pop and nudge

One emphasis per change, so the pill gets noticed once and never keeps moving.

| Change | Emphasis |
|---|---|
| appear | the `appear` spring itself, no extra |
| driving to editing | `pop` on the capsule, ring keeps spinning (the arc colour does not change) |
| editing to updated | check draws on (stroke 0 to 1, 200 ms ease-out) with `iconSwap`, then `pop` |
| editing to failed | `nudge`, once, with the red icon in `iconSwap` |
| driving to waiting | `nudge` once. It needs the person, so it is the one state that moves sideways of the others |
| waiting to driving | none |
| updated / failed to driving | none |

`pop` and `nudge` transform the capsule only, never its layout, so neighbours do not
shift. The ring spinner keeps rotating through every state change until `iconSwap`
replaces it. The glow (viewer) fades between colours over `morph`, never snaps.

## Reduced motion

With `prefers-reduced-motion` (web), Reduce Motion (iOS) or animator duration scale 0
(Android): no spring, no pop, no nudge, no spinner rotation (show the static ring
with the arc). State changes become a 120 ms cross-fade, and width changes snap.
The in-app and viewer pills must both read it, not only one.

## Haptics

Haptics tell the person holding the device what the pill just did, so only the
transitions that need attention get one. Never on appear, `driving`, `editing` or any
dismissal. At most one haptic per second per pill.

| Change | iOS (UIKit) | Android |
|---|---|---|
| editing to updated / in-app done | `UINotificationFeedbackGenerator` `.success` | `HapticFeedbackConstants.CONFIRM` (API 30+), else `VIRTUAL_KEY` |
| editing to failed / in-app error | `.error` | `REJECT` (API 30+), else `LONG_PRESS` |
| driving to waiting | `UIImpactFeedbackGenerator` `.light` | `CLOCK_TICK` |
| Take over tapped (viewer) | `.light` impact if the browser allows it | `navigator.vibrate(10)` where supported |

- In-app (liveswap loader): haptics fire from the loader on a physical device. A
  simulator, emulator or Revyl cloud device has none, so the call is a harmless no-op.
  Respect the system's haptics setting. Android's `performHapticFeedback` needs no
  permission and works from the decor view the pill already uses.
- Handset app (iOS client, on an iPhone in hand): the viewer pill is native there, so
  it uses the UIKit generators in the table above, exactly as the in-app pill does.
  This is the main place the viewer pill buzzes. The Mac app has no haptics; it
  follows the same motion tokens and skips the haptic column (trackpad feedback
  only on the Take over click, if at all).
- Device in hand running liveswap: the in-app pill buzzes from the loader as above.
  If the same iPhone or Android device shows both the in-app pill and a Handset or
  browser viewer pill for one change, only the in-app pill fires the haptic, so a
  single change never buzzes twice. A viewer pill checks whether the target is the
  device it runs on (Handset knows this) and stays silent if so.
- Web viewer: iOS Safari has no `navigator.vibrate`, and web code cannot trigger a
  haptic outside a tap, so on an iPhone browser the viewer pill is silent apart from
  any tap the person makes on Take over. Do not rely on the hidden-checkbox-switch
  trick without testing it on a device first. Android Chrome supports
  `navigator.vibrate`, so there the success and failure buzzes can fire:
  success `[12]`, failure `[12, 50, 12]`, waiting `[8]`.
- A viewer that cannot vibrate does nothing. Haptics are never a replacement for the
  visual change.

## Checks

- Every transition above is exercised in a test or a recorded run, light and dark.
- A burst of states inside 120 ms ends on the last one with no stuck intermediate.
- Reduced motion shows the static ring and snaps width.
- On a phone-width viewer, the widest label ("Updated in 0.3 s" with the Take over icon) fits
  within the frame minus 32 px or truncates cleanly.
- A frame-time trace of the morph shows no layout thrash in the stream's host page:
  animate `transform` and `opacity` for pop, nudge and appear, and width only for the
  morph.

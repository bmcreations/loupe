# Loupe embed host SDK

Load `sdk/embed/index.js` as a classic browser script in the page that owns
the Loupe iframe. From the repository root, CommonJS callers can use
`const loupeHostSDK = require('./sdk/embed')`. The SDK has no editor or npm
dependencies. Run its tests with `node sdk/embed/index.test.mjs`.

```js
const { createLoupeEmbed } = loupeHostSDK();
const viewer = createLoupeEmbed(document.querySelector('#device'), {
  origin: 'https://loupe.example',
  hostActions: true,
  theme: { bg: '#202124', fg: '#fafafa', accent: '#80bfff' },
});
viewer.on('state', updateToolbar);
viewer.on('captured', showPreview);
picker.onchange = () => viewer.selectTarget(picker.value || null);
inspect.onclick = () => viewer.action('inspect');
capture.onclick = () => viewer.action('capture');
```

Set the iframe URL to a trusted Loupe page with `?embed=1`. The SDK checks
`origin` against the iframe URL and accepts replies only from that window and
origin. Pairing and the server's allowed frame ancestors are separate from
the handshake. See [Embedded views](../../docs/security.md#embedded-views).

The host supplies the device picker after hello. Set `hostActions: true`
when the host also draws Flag, Inspect and Capture. In this mode the SDK
accepts one capture within ten seconds of a request. Version 1 has no request
IDs, so wait for a reply or timeout before requesting another. A capture
requested before the first frame arrives gets no reply. The handshake timeout
event only covers startup. With the default dock, the viewer can also send a capture on a user click. Each PNG
contains the full unmasked screen.

- Subscribe with `on(name, listener)`. The return value unsubscribes.
  Events include `load`, `ready`, `timeout`, `state`, `captured`, `flagRaised`,
  `openSource` and `likelySource`. The handshake times out after 30 seconds.
- Check `supports('actions')`, `supports('theme')`, `supports('targets')` or
  `supports('follow')` after `ready`. Commands return whether a message was sent.
- `action(name)` accepts `flag`, `inspect`, `capture`, `home`, `rotate`,
  `keyboard` or `takeover`. `selectTarget(id)` pins a device and
  `selectTarget(null)` resumes following. `follow(mode)` sets `active` or
  `session:<id>`.
- `setTheme(colors)` replaces the palette. Supply literal CSS colors for
  `bg`, `surface`, `border`, `fg`, `muted` and `accent` as needed.
- Call `dispose()` when removing the iframe to stop retries and detach listeners.

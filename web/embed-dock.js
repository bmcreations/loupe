// hostHasTool is whether the embedded view's dock leaves a tool to the page
// around it, which draws its own button for it and sends the command.
export function hostHasTool(name, hostActions) {
  return hostActions === true && ['flag', 'inspect', 'capture'].includes(name);
}

// dockFocus is the tool that takes the focus from a dock button that was just
// hidden: Capture, or else the first one that can hold it. `tools` maps names
// to buttons. Null when none can.
export function dockFocus(tools) {
  const can = (b) => !!b && !b.hidden && !b.disabled;
  return can(tools.capture) ? tools.capture : Object.values(tools).find(can) || null;
}

// Targets the server has no Rotator for: a physical iPhone, an apksim app, the
// cloud devices and the synthetic one. Any other that cannot turn answers with
// an error, which the page shows.
const cannotRotate = (id) => /^(ios|apksim|revyl|argent|limrun):|^synthetic$/.test(String(id || ''));

// The dock: the embedded view's controls in one pill under the device, in place
// of the corner clusters. An icon is the inside of a 24 by 24 stroked svg.
const EMBED_TOOLS = [
  ['flag', 'Flag for an agent', '<path d="M6 21V4"/><path d="M6 5h11l-2.5 4L17 13H6"/>'],
  ['inspect', 'Inspect', '<circle cx="11" cy="11" r="6"/><path d="M20 20l-4.3-4.3"/>'],
  ['capture', 'Capture', '<rect x="4" y="7" width="16" height="12" rx="2"/><circle cx="12" cy="13" r="3"/><path d="M9 7l1.2-2h3.6L15 7"/>'],
  ['home', 'Home', '<path d="M4 11l8-6 8 6"/><path d="M6 10v9h12v-9"/>'],
  ['rotate', 'Rotate', '<path d="M3 12a9 9 0 1 1 2.6 6.4"/><path d="M3 21v-6h6"/>'],
  ['keyboard', 'Keyboard', '<rect x="3" y="6" width="18" height="12" rx="2"/><path d="M7 10h.01M11 10h.01M15 10h.01M7 14h10"/>'],
];
// What a guest is not offered; see ownerOnly.
const EMBED_OWNER_TOOLS = ['flag', 'inspect', 'rotate'];

export function mount(document, deps) {
  const { guest, focused, targetOS, keyboard, action, report, download, shotFilename } = deps;
  const root = document.createElement('div');
  root.id = 'embedDock';
  root.className = 'embedDock';
  root.setAttribute('role', 'toolbar');
  root.setAttribute('aria-label', 'Device controls');
  root.hidden = true;
  const take = document.createElement('button');
  take.type = 'button';
  take.className = 'embedTake';
  take.textContent = 'Take Over';
  take.hidden = true;
  take.addEventListener('click', () => action('takeover'));
  const driving = document.createElement('span');
  driving.className = 'embedDriving';
  driving.setAttribute('role', 'status');
  const row = document.createElement('div');
  row.className = 'embedTools';
  const tools = {};
  for (const [name, label, icon] of EMBED_TOOLS) {
    if (guest && EMBED_OWNER_TOOLS.includes(name)) continue;
    const b = document.createElement('button');
    b.type = 'button';
    b.className = 'embedTool';
    b.title = label;
    b.setAttribute('aria-label', label);
    b.innerHTML = `<svg viewBox="0 0 24 24" aria-hidden="true">${icon}</svg>`;
    // The keyboard's field would lose focus to the press, as on #kbdBtn.
    if (name === 'keyboard') b.addEventListener('pointerdown', (e) => e.preventDefault());
    b.addEventListener('click', () => action(name));
    tools[name] = b;
    row.append(b);
  }
  root.append(take, driving, row);
  document.body.append(root);
  return {
    paint, run: runEmbedAction,
    flagPicture: () => !guest && embedCan('capture') ? embedPicture(true) : null,
  };

  // embedCan says whether an action has something to act on now. The buttons and
  // the host's loupe.action both go by it.
  function embedCan(name) {
    const p = focused();
    if (!p.info || (guest && EMBED_OWNER_TOOLS.includes(name))) return false;
    switch (name) {
      case 'home': return p.hasControl() && ['android', 'ios'].includes(targetOS(p.targetId));
      case 'rotate': return p.hasControl() && !cannotRotate(p.targetId);
      case 'keyboard': return keyboard.offered();
      case 'takeover': return p.open && p.hasControl();
      case 'capture': return p.open && p.hasPicture;
      default: return true;
    }
  }

  function paint({ visible, hostActions }) {
    const p = focused();
    root.hidden = !visible || !p.targetId;
    const agent = (p.agent && p.agent.state) || 'idle';
    const mine = !!p.heldBySelf && agent !== 'idle' && agent !== 'driving';
    const focus = document.activeElement;
    const offer = agent === 'driving' && embedCan('takeover');
    take.hidden = !offer;
    const says = mine ? 'You\u2019re driving \u2014 agent paused' : '';
    if (driving.textContent !== says) driving.textContent = says;
    for (const [name, b] of Object.entries(tools)) {
      b.hidden = hostHasTool(name, hostActions);
      b.disabled = !embedCan(name);
    }
    const pressed = { flag: p.mods.flag.on(), inspect: p.mods.inspect.isOn(), keyboard: keyboard.isOpen() };
    for (const [name, on] of Object.entries(pressed)) {
      if (tools[name]) tools[name].setAttribute('aria-pressed', String(on));
    }
    if (focus && focus.hidden && root.contains(focus)) {
      const next = dockFocus(tools);
      if (next) next.focus();
    }
    document.documentElement.classList.toggle('embed-held', mine);
  }

  // embedPicture is the canvas as the person sees it: a simulator in landscape
  // streams a portrait picture that only the page turns (see layoutScreen).
  function embedPicture(copy = false) {
    const p = focused();
    const src = p.els.canvas;
    const q = p.contentTurn || 0;
    if (!q && !copy) return src;
    const out = document.createElement('canvas');
    out.width = q % 2 ? src.height : src.width;
    out.height = q % 2 ? src.width : src.height;
    const ctx = out.getContext('2d');
    ctx.save();
    ctx.translate(out.width / 2, out.height / 2);
    ctx.rotate(q * Math.PI / 2);
    ctx.drawImage(src, -src.width / 2, -src.height / 2);
    ctx.restore();
    return out;
  }

  // embedCapture answers a host with the picture, in the same turn. With no host
  // to take it, the PNG is downloaded.
  function embedCapture() {
    const target = focused().targetId;
    const pic = embedPicture();
    if (deps.hosted()) return { target, dataUrl: pic.toDataURL('image/png'), width: pic.width, height: pic.height };
    const name = shotFilename(null, target, new Date());
    return new Promise((resolve, reject) => {
      pic.toBlob((blob) => {
        if (!blob) { reject(new Error('canvas produced nothing')); return; }
        download(new File([blob], name, { type: 'image/png' }));
        resolve();
      }, 'image/png');
    });
  }

  // runEmbedAction is a press in the dock or a loupe.action from the host. It
  // runs inside the click, which iOS needs before it raises a keyboard. Only a
  // hosted capture returns anything.
  function runEmbedAction(name, flagCapture) {
    const p = focused();
    const fail = (err) => {
      const message = (err && err.message) || String(err);
      deps.toast(message);
      report({ event: 'embed-action-error', action: name, err: message });
    };
    const run = {
      flag: () => p.mods.flag.toggle(flagCapture),
      // Inspect's boxes are drawn for the untransformed picture.
      inspect: () => { deps.exitZoom(); p.mods.inspect.run(); },
      capture: embedCapture,
      home: () => (targetOS(p.targetId) === 'ios' ? deps.pressIOSButton('home') : deps.pressAndroidKey(3)), // KEYCODE_HOME
      rotate: deps.rotateDevice,
      keyboard: () => { if (keyboard.isOpen()) keyboard.close(); else keyboard.open(); },
      takeover: () => deps.sendTakeOver(p),
    }[name];
    try {
      if (!run || !embedCan(name)) throw new Error('Not available on this device right now');
      report({ event: 'embed-action', action: name });
      const result = run();
      if (result && typeof result.then === 'function') { result.then(null, fail); return null; }
      return name === 'capture' ? result : null;
    } catch (err) {
      fail(err);
      return null;
    }
  }
}

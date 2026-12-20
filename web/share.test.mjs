// Tests for a share guest's page: the scope read off /api/auth, the routes
// the page may call, the pill's lines and the ended screen.
// Run: node web/share.test.mjs
import assert from 'node:assert/strict';
import {
  shareFromAuth, shareAllows, shareBadge, clockText, ownerShare, shutDownState, shareLapsed, shareBadgeShort, authRole, unsureState, authKnown, shareDeadline,
} from './states.js';

let failures = 0;
function test(name, fn) {
  try { fn(); console.log(`  PASS ${name}`); }
  catch (err) { failures++; console.log(`  FAIL ${name}\n        ${err.message}`); }
}

const at = (h, m) => new Date(2026, 11, 12, h, m).getTime();
const scoped = (scope) => ({ method: 'session', pairing: true, canPair: false, session: { label: 'guest' }, scope });

test('the owner and a plain paired session have no share', () => {
  assert.equal(shareFromAuth({ method: 'master', pairing: true, canPair: true }), null);
  assert.equal(shareFromAuth({ method: 'session', session: {} }), null);
  assert.equal(shareFromAuth({ method: 'none' }), null);
  assert.equal(shareFromAuth(null), null);
  assert.equal(shareFromAuth(scoped({ perm: 'control' })), null, 'a scope without a target is no share');
});

test('a scope gives the target, perm, deadline and id', () => {
  const end = new Date(at(14, 31)).toISOString();
  const s = shareFromAuth(scoped({ target: 'emulator-5554', perm: 'control', notAfter: end, share: 'shr_1' }));
  assert.deepEqual(s, { target: 'emulator-5554', perm: 'control', notAfter: at(14, 31), id: 'shr_1', by: '' });
});

test('a perm other than control reads as view only', () => {
  for (const perm of ['view', '', undefined, 'admin', 'CONTROL']) {
    assert.equal(shareFromAuth(scoped({ target: 't', perm })).perm, 'view', String(perm));
  }
});

test('a sharer name is used when the server sends one', () => {
  assert.equal(shareFromAuth(scoped({ target: 't', perm: 'view', by: 'Brandon' })).by, 'Brandon');
});

test('no share allows everything', () => {
  assert.equal(shareAllows(null, 'POST', '/api/devices/boot'), true);
});

const view = { target: 'sim:A', perm: 'view', notAfter: 0, id: 'shr_v', by: '' };
const control = { ...view, perm: 'control', id: 'shr_c' };

test('a view share reads its own device and nothing else', () => {
  assert.equal(shareAllows(view, 'GET', '/api/auth'), true);
  assert.equal(shareAllows(view, 'GET', '/api/targets'), true);
  assert.equal(shareAllows(view, 'GET', '/api/screenshot?target=sim%3AA'), true);
  assert.equal(shareAllows(view, 'GET', '/api/ui?target=sim:A'), true);
  assert.equal(shareAllows(view, 'GET', '/api/ui?target=sim:B'), false, 'another target');
  // The server reads a missing target as the scoped one (scopedRoute).
  assert.equal(shareAllows(view, 'GET', '/api/ui'), true, 'no target');
});

test('a guest may poll its own target\'s preview, and start none', () => {
  assert.equal(shareAllows(view, 'GET', '/api/preview?target=sim:A&seq=0&wait=25s'), true);
  assert.equal(shareAllows(view, 'GET', '/api/preview?target=sim:B'), false, 'another target');
  assert.equal(shareAllows(view, 'POST', '/api/preview?target=sim:A'), false);
  assert.equal(shareAllows(view, 'POST', '/api/preview/start?target=sim:A'), false);
});

test('a view share sends no input', () => {
  assert.equal(shareAllows(view, 'POST', '/api/input?target=sim:A'), false);
  assert.equal(shareAllows(view, 'POST', '/api/sequence?target=sim:A'), false);
  assert.equal(shareAllows(view, 'POST', '/api/claims?target=sim:A'), false);
});

test('a control share drives its own device only', () => {
  assert.equal(shareAllows(control, 'POST', '/api/input?target=sim:A'), true);
  assert.equal(shareAllows(control, 'POST', '/api/input?target=sim:B'), false);
  assert.equal(shareAllows(control, 'DELETE', '/api/claims?target=sim:A'), true);
});

test('owner routes are refused for either perm', () => {
  for (const s of [view, control]) {
    for (const [m, u] of [
      ['GET', '/api/app?target=sim:A'], ['GET', '/api/config'], ['GET', '/api/settings?target=sim:A'],
      ['GET', '/api/devices/options'], ['GET', '/api/extensions'], ['GET', '/api/events'],
      ['GET', '/api/transactions?target=sim:A'], ['POST', '/api/log'], ['GET', '/api/shares'],
      ['DELETE', '/api/shares/shr_c'], ['POST', '/api/devices/boot?target=sim:A'],
    ]) assert.equal(shareAllows(s, m, u), false, `${s.perm} ${m} ${u}`);
  }
});

test('static assets load, but not by a method that writes', () => {
  assert.equal(shareAllows(view, 'GET', '/app.js'), true);
  assert.equal(shareAllows(view, 'GET', 'http://host.example/style.css'), true);
  assert.equal(shareAllows(view, 'POST', '/app.js'), false);
});

test('the guest badge says who, what and until when', () => {
  assert.equal(shareBadge({ ...view, notAfter: at(14, 31) }), 'Shared with you · view only · ends 14:31');
  assert.equal(shareBadge({ ...control, notAfter: at(9, 5) }), 'Shared with you · ends 09:05');
  assert.equal(shareBadge({ ...control, by: 'Brandon' }), 'Shared by Brandon');
  assert.equal(shareBadge(null), '');
});

test('clockText is local HH:MM, empty for junk', () => {
  assert.equal(clockText(at(7, 3)), '07:03');
  assert.equal(clockText(NaN), '');
});

test('the owner line takes the live, unexpired shares of the focused device', () => {
  const now = at(13, 0);
  const iso = (h, m) => new Date(at(h, m)).toISOString();
  const list = [
    { id: 'a', target: 'sim:A', live: true, notAfter: iso(14, 0) },
    { id: 'b', target: 'sim:A', live: true, notAfter: iso(15, 30) },
    { id: 'c', target: 'sim:A', live: false, notAfter: iso(16, 0) },
    { id: 'd', target: 'sim:A', live: true, notAfter: iso(12, 0) },
    { id: 'e', target: 'sim:B', live: true, notAfter: iso(17, 0) },
  ];
  assert.deepEqual(ownerShare(list, 'sim:A', now), { ids: ['a', 'b'], until: at(15, 30), text: 'Shared until 15:30' });
  assert.equal(ownerShare(list, 'sim:C', now), null);
  assert.equal(ownerShare(list, null, now), null);
  assert.equal(ownerShare({ error: 'forbidden' }, 'sim:A', now), null);
});

test('a share that ended says so and offers nothing to retry', () => {
  const s = shutDownState({ label: 'Pixel 10', reason: 'shareEnded' });
  assert.equal(s.title, 'This share has ended');
  assert.deepEqual(s.actions, []);
});

test('a reload after the share ended reads as lapsed; a stranger and the owner do not', () => {
  const mem = () => { const m = new Map(); return { getItem: (k) => (m.has(k) ? m.get(k) : null), setItem: (k, v) => m.set(k, String(v)), removeItem: (k) => m.delete(k) }; };
  const none = { method: 'none' };
  const live = scoped({ target: 'emulator-5554', perm: 'view', notAfter: '2026-12-12T14:31:00Z', share: 'shr_1' });
  const guest = mem();
  assert.equal(shareLapsed(guest, none), false, 'a stranger never had a share');
  assert.equal(shareLapsed(guest, live), false, 'a live share is not lapsed');
  assert.equal(shareLapsed(guest, none), true, 'the same page after the share ended');
  assert.equal(shareLapsed(guest, null), false, 'no answer is not proof the share ended');
  assert.equal(shareLapsed(guest, { method: 'master' }), false);
  assert.equal(shareLapsed(guest, none), false, 'signing in as the owner clears the note');
  assert.equal(shareLapsed(null, none), false, 'no storage');
  const throwing = { getItem() { throw new Error('denied'); }, setItem() { throw new Error('denied'); }, removeItem() {} };
  assert.equal(shareLapsed(throwing, none), false);
});

test('a phone gets the badge without who shared it, deadline kept', () => {
  const notAfter = at(14, 31);
  assert.equal(shareBadgeShort({ perm: 'view', notAfter, by: 'Brandon' }), 'View only · ends 14:31');
  assert.equal(shareBadgeShort({ perm: 'control', notAfter }), 'Ends 14:31');
  assert.equal(shareBadgeShort({ perm: 'control', notAfter: 0 }), 'Shared');
  assert.equal(shareBadgeShort(null), '');
});

test('only a positive answer makes the owner page; no answer or a garbled scope locks it', () => {
  const mem = () => { const m = new Map(); return { getItem: (k) => (m.has(k) ? m.get(k) : null), setItem: (k, v) => m.set(k, String(v)), removeItem: (k) => m.delete(k) }; };
  const st = mem();
  assert.equal(authRole(st, { method: 'master' }).role, 'owner');
  assert.equal(authRole(st, { method: 'session', session: {} }).role, 'owner', 'a plain paired phone');
  assert.equal(authRole(st, { method: 'none' }).role, 'owner', 'signed out, never had a share: the usual unreachable page');
  // No answer at all: the head script gave up, or a slow read hit the ceiling.
  for (const a of [null, undefined, {}, { method: 7 }, 'master']) {
    assert.equal(authRole(st, a).role, 'unsure', `no answer ${JSON.stringify(a)} must not be the owner page`);
  }
  // A scope that does not parse is still a scope: locked, never the owner page.
  assert.equal(authRole(st, scoped({ perm: 'control' })).role, 'unsure');
  assert.equal(authRole(st, scoped('emulator-5554')).role, 'unsure');
  const live = authRole(st, scoped({ target: 'emulator-5554', perm: 'view', notAfter: new Date(at(14, 31)).toISOString(), share: 'shr_1' }));
  assert.equal(live.role, 'share');
  assert.equal(live.share.target, 'emulator-5554');
  assert.equal(authRole(st, { method: 'none' }).role, 'lapsed', 'the same browser after the share ended');
  assert.equal(authRole(st, null).role, 'unsure', 'a failed read on a guest browser stays locked');
  assert.equal(authRole(st, { method: 'master' }).role, 'owner');
  assert.equal(authRole(st, { method: 'none' }).role, 'owner', 'the owner signing in clears the note');
});

test('an unknown method or a scope missing a part locks the page, never the owner page', () => {
  const st = { getItem: () => null, setItem() {}, removeItem() {} };
  const whole = { target: 'emulator-5554', perm: 'view', notAfter: '2026-12-12T14:31:00Z', share: 'shr_1' };
  assert.equal(authKnown(scoped(whole)), true);
  assert.equal(authRole(st, scoped(whole)).role, 'share');
  const bad = {
    unknownMethod: { method: 'admin' },
    emptyMethod: { method: '' },
    caseMethod: { method: 'Master' },
    masterWithScope: { method: 'master', scope: whole },
    noneWithScope: { method: 'none', scope: whole },
    noTarget: scoped({ ...whole, target: '' }),
    badPerm: scoped({ ...whole, perm: 'owner' }),
    noDeadline: scoped({ ...whole, notAfter: undefined }),
    badDeadline: scoped({ ...whole, notAfter: 'soon' }),
    noShare: scoped({ ...whole, share: undefined }),
    scopeArrayish: scoped(['emulator-5554']),
  };
  for (const [name, a] of Object.entries(bad)) {
    assert.equal(authKnown(a), false, `${name} counted as known`);
    assert.equal(authRole(st, a).role, 'unsure', `${name} was not locked`);
  }
});

// fakeClock drives shareDeadline without real time: timers fire when run().
function fakeClock(start) {
  let t = start;
  let timers = [];
  let id = 0;
  return {
    now: () => t,
    setTimer: (fn, ms) => { timers.push({ id: ++id, fn, due: t + ms, ms }); return id; },
    clearTimer: (h) => { timers = timers.filter((x) => x.id !== h); },
    // advance moves the clock and fires every timer now due, in order.
    advance(ms) {
      t += ms;
      for (let n = 0; n < 1000; n++) {
        timers.sort((a, b) => a.due - b.due);
        const next = timers[0];
        if (!next || next.due > t) return;
        timers.shift();
        next.fn();
      }
    },
    pending: () => timers.length,
    delays: () => timers.map((x) => x.ms),
  };
}

test('a share ends at its deadline by the page clock, with no server to say so', () => {
  const c = fakeClock(at(14, 0));
  let ended = 0;
  shareDeadline({ notAfter: at(14, 31) }, () => ended++, c);
  c.advance(30 * 60e3);
  assert.equal(ended, 0, 'not before the deadline');
  c.advance(60e3);
  assert.equal(ended, 1, 'at the deadline');
  c.advance(60 * 60e3);
  assert.equal(ended, 1, 'once');
  assert.equal(c.pending(), 0, 'nothing left armed');
});

test('a deadline already past ends on the next turn; a long one re-arms within a timer\'s range', () => {
  const past = fakeClock(at(15, 0));
  let ended = 0;
  shareDeadline({ notAfter: at(14, 31) }, () => ended++, past);
  assert.equal(ended, 0, 'not synchronously');
  past.advance(0);
  assert.equal(ended, 1);
  const far = fakeClock(0);
  let farEnded = 0;
  const days = 40 * 86400e3;
  shareDeadline({ notAfter: days }, () => farEnded++, far);
  assert.ok(far.delays()[0] <= 0x7fffffff, 'no delay a browser would overflow');
  far.advance(days - 1);
  assert.equal(farEnded, 0);
  far.advance(1);
  assert.equal(farEnded, 1);
});

test('a timer that fires early re-arms; cancel stops it; no deadline arms nothing', () => {
  const c = fakeClock(0);
  let ended = 0;
  // The first timer fires 5ms short of its due time, as a browser's can.
  let first = true;
  const early = { ...c, setTimer: (fn, ms) => { const d = first ? Math.max(0, ms - 5) : ms; first = false; return c.setTimer(fn, d); } };
  shareDeadline({ notAfter: 1000 }, () => ended++, early);
  c.advance(995);
  assert.equal(ended, 0, 'early fire does not end the share');
  c.advance(5);
  assert.equal(ended, 1);
  const k = fakeClock(0);
  let cancelled = 0;
  const cancel = shareDeadline({ notAfter: 1000 }, () => cancelled++, k);
  cancel();
  k.advance(5000);
  assert.equal(cancelled, 0);
  for (const s of [null, {}, { notAfter: 0 }, { notAfter: NaN }]) {
    const z = fakeClock(0);
    shareDeadline(s, () => assert.fail('ended'), z);
    assert.equal(z.pending(), 0);
  }
});

test('the locked page offers only a reload', () => {
  const s = unsureState({ hostname: 'example.test' });
  assert.deepEqual(s.actions.map((a) => a.id), ['reload']);
});

if (failures) {
  console.log(`\n${failures} failing`);
  process.exit(1);
}
console.log('\nall passing');

// Tests for turning a simulator's picture by /api/frame's contentRotation, and
// for mapping a pointer on the turned picture back into the stream's own
// pixels. Run: node web/contentturn.test.mjs
//
// A simulator rotated to landscape keeps streaming its portrait framebuffer
// with the app drawn sideways inside it; /api/frame says how many clockwise
// quarter turns show it upright (3 for landscapeLeft, 1 for landscapeRight).
// The sizes are an iPhone 16's portrait stream, 1179x2556: non-square, so a
// swapped axis or a wrong pivot shows up as a wrong number rather than a
// coincidence.
import assert from 'node:assert/strict';

const {
  answerOrder, clearsFrameOnFailure, contentTurnFor, isTimeout, turnAnswerAction, turnPoint,
  unturnPoint, unturnVector, turnedBox, turnedPlacement, turnedArt, withTimeout,
} = await import('./orientation.js');

let failures = 0;
function test(name, fn) {
  try { fn(); console.log(`  PASS ${name}`); }
  catch (err) { failures++; console.log(`  FAIL ${name}\n        ${err.message}`); }
}

// apply runs a point through a CSS transform list made of translate() and
// rotate() steps, with transform-origin 0 0 and y pointing down, which is how
// the browser does it: the right-most function applies first.
function apply(transform, x, y) {
  const steps = [...transform.matchAll(/(translate|rotate)\(([^)]*)\)/g)].reverse();
  for (const [, fn, args] of steps) {
    if (fn === 'translate') {
      const [tx, ty] = args.split(',').map((s) => parseFloat(s));
      x += tx; y += ty;
    } else {
      const deg = parseFloat(args);
      const r = (deg * Math.PI) / 180;
      const c = Math.round(Math.cos(r)), s = Math.round(Math.sin(r));
      [x, y] = [x * c - y * s, x * s + y * c];
    }
  }
  return [x, y];
}

const close = (a, b) => assert.ok(Math.abs(a[0] - b[0]) < 1e-9 && Math.abs(a[1] - b[1]) < 1e-9,
  `expected [${b}], got [${a}]`);

const W = 1179, H = 2556;

test('only a simulator target takes contentRotation', () => {
  const frame = { contentRotation: 3 };
  assert.equal(contentTurnFor(frame, 'sim:76EF000F-0000'), 3);
  // Android sets it for an orientation-locked app; the client leaves that as
  // it was until someone decides what the page should do there.
  assert.equal(contentTurnFor(frame, 'emulator-5554'), 0);
  assert.equal(contentTurnFor(frame, 'avd:pixel_10'), 0);
  assert.equal(contentTurnFor(frame, 'ios:00008110-0011'), 0);
  assert.equal(contentTurnFor(frame, ''), 0);
  assert.equal(contentTurnFor(frame, undefined), 0);
});

test('a missing or bad contentRotation is no turn', () => {
  assert.equal(contentTurnFor(null, 'sim:A'), 0);
  assert.equal(contentTurnFor({}, 'sim:A'), 0);
  assert.equal(contentTurnFor({ contentRotation: 'x' }, 'sim:A'), 0);
  assert.equal(contentTurnFor({ contentRotation: 5 }, 'sim:A'), 1);
  assert.equal(contentTurnFor({ contentRotation: -1 }, 'sim:A'), 3);
});

test('a frame rotation alone never turns the picture', () => {
  // frame.rotation is the bezel art's turn, which Android already draws.
  assert.equal(contentTurnFor({ rotation: 1 }, 'sim:A'), 0);
});

test('one clockwise turn puts the picture\'s top-left at the top-right', () => {
  close(turnPoint(1, 0, 0), [1, 0]);
  close(turnPoint(1, 1, 0), [1, 1]);
  close(turnPoint(1, 0, 1), [0, 0]);
});

test('three clockwise turns put the picture\'s top-left at the bottom-left', () => {
  // landscapeLeft: the app is drawn clockwise in the framebuffer, so its own
  // top-left is at the framebuffer's top-right, and three more clockwise
  // turns bring that corner to the display's top-left.
  close(turnPoint(3, 0, 0), [0, 1]);
  close(turnPoint(3, 1, 0), [0, 0]);
  close(turnPoint(3, 1, 1), [1, 0]);
});

test('two turns flip both axes and no turn changes nothing', () => {
  close(turnPoint(2, 0.25, 0.1), [0.75, 0.9]);
  close(turnPoint(0, 0.25, 0.1), [0.25, 0.1]);
});

const samples = [[0, 0], [1, 0], [0, 1], [1, 1], [0.5, 0.5], [0.2, 0.7], [0.9, 0.05]];

for (const q of [0, 1, 2, 3]) {
  test(`unturnPoint undoes turnPoint at ${q} turns, corners and centre`, () => {
    for (const [x, y] of samples) {
      close(unturnPoint(q, ...turnPoint(q, x, y)), [x, y]);
      close(turnPoint(q, ...unturnPoint(q, x, y)), [x, y]);
    }
  });

  test(`turnPoint agrees with the CSS turn the page draws at ${q} turns`, () => {
    // The canvas is W x H scaled by s and turned about its top-left by
    // turnedArt; a stream fraction must land where turnPoint says, as a
    // fraction of the turned box.
    const s = 0.25;
    const w = W * s, h = H * s;
    const { transform } = turnedArt(q, w, h);
    const box = turnedBox(q, w, h);
    for (const [x, y] of samples) {
      const [px, py] = transform ? apply(transform, x * w, y * h) : [x * w, y * h];
      close([px / box.width, py / box.height], turnPoint(q, x, y));
    }
  });

  test(`a pointer on the turned box maps back to device pixels at ${q} turns`, () => {
    // What pane.js does: normalise in the turned bounding box, unturn, scale
    // by the stream's own size. Device pixels for a simulator are the
    // portrait framebuffer's, which is what /api/input takes.
    const s = 0.5;
    const box = turnedBox(q, W * s, H * s);
    const { transform } = turnedArt(q, W * s, H * s);
    for (const [dx, dy] of [[0, 0], [W - 1, 0], [0, H - 1], [W - 1, H - 1], [W / 2, H / 2], [100, 2000]]) {
      const [px, py] = transform ? apply(transform, dx * s, dy * s) : [dx * s, dy * s];
      const [u, v] = unturnPoint(q, px / box.width, py / box.height);
      close([u * W, v * H], [dx, dy]);
    }
  });
}

test('the turned box swaps its sides on an odd turn only', () => {
  assert.deepEqual(turnedBox(0, W, H), { width: W, height: H });
  assert.deepEqual(turnedBox(1, W, H), { width: H, height: W });
  assert.deepEqual(turnedBox(2, W, H), { width: W, height: H });
  assert.deepEqual(turnedBox(3, W, H), { width: H, height: W });
});

test('a wheel vector turns back with the point', () => {
  // Scrolling right on a picture turned once clockwise is scrolling up the
  // device's own framebuffer: display +x is the stream's -y.
  assert.deepEqual(unturnVector(0, 1, 0), [1, 0]);
  assert.deepEqual(unturnVector(1, 1, 0), [0, -1]);
  assert.deepEqual(unturnVector(1, 0, 1), [1, 0]);
  assert.deepEqual(unturnVector(2, 1, 2), [-1, -2]);
  assert.deepEqual(unturnVector(3, 1, 0), [0, 1]);
  assert.deepEqual(unturnVector(3, 0, 1), [-1, 0]);
});

test('unturnVector is the linear part of unturnPoint', () => {
  for (const q of [0, 1, 2, 3]) {
    const [ox, oy] = unturnPoint(q, 0.5, 0.5);
    const [ex, ey] = unturnPoint(q, 0.5 + 0.1, 0.5 - 0.2);
    const [vx, vy] = unturnVector(q, 0.1, -0.2);
    close([ex - ox, ey - oy], [vx, vy]);
  }
});

test('turnedPlacement turns a placed node with the box around it', () => {
  // The canvas sits at the display rect inside the bezel; once the whole
  // bezel is turned, the display's top-left corner must land where the
  // turned box puts that point.
  const boxW = 300, boxH = 620, left = 15, top = 14;
  for (const q of [1, 2, 3]) {
    const t = turnedPlacement(q, boxW, boxH, left, top);
    const box = turnedBox(q, boxW, boxH);
    const [px, py] = apply(t, 0, 0);
    close([px / box.width, py / box.height], turnPoint(q, left / boxW, top / boxH));
  }
});

test('turnedPlacement keeps a node\'s own transform innermost', () => {
  const inner = 'translate(10px, 0px) rotate(90deg)';
  const t = turnedPlacement(1, 300, 620, 5, 6, inner);
  assert.ok(t.endsWith(inner), t);
  // The node's own origin goes through its inner turn, then the offset, then
  // the box's turn.
  const [x, y] = apply(t, 0, 0);
  const [ix, iy] = apply(inner, 0, 0);
  close([x, y], apply(turnedArt(1, 300, 620).transform, ix + 5, iy + 6));
});

test('turnedPlacement with no turn is the node\'s own offset and transform', () => {
  assert.equal(turnedPlacement(0, 300, 620, 5, 6, ''), 'translate(5px, 6px)');
  assert.equal(turnedPlacement(0, 300, 620, 5, 6, 'rotate(90deg)'), 'translate(5px, 6px) rotate(90deg)');
});

// Android regression: the bezel art's own turn, which is how Android draws a
// rotated skin, must come out exactly as it did before contentRotation.
test('turnedArt is unchanged for Android\'s frame rotation', () => {
  assert.equal(turnedArt(0, 300, 620).transform, '');
  assert.equal(turnedArt(1, 300, 620).transform, 'translate(620px, 0px) rotate(90deg)');
  assert.equal(turnedArt(2, 300, 620).transform, 'translate(300px, 620px) rotate(180deg)');
  assert.equal(turnedArt(3, 300, 620).transform, 'translate(0px, 300px) rotate(270deg)');
  assert.equal(turnedArt(1, 300, 620, 299, 619).transform, 'translate(619px, 0px) rotate(90deg)');
});

test('an Android target maps the pointer exactly as before', () => {
  // contentTurnFor is 0 for any id that is not sim:, so the pointer path is
  // the identity on the fraction pane.js always used.
  const q = contentTurnFor({ contentRotation: 1, rotation: 1 }, 'emulator-5554');
  for (const [x, y] of samples) close(unturnPoint(q, x, y), [x, y]);
  assert.deepEqual(unturnVector(q, 0.5, -1), [0.5, -1]);
});

// The race the guard is for: a 3s poll asked before a rotate, the rotate's
// refresh asked after it and drawn first, then the poll's answer arriving with
// the old turn. It must not be drawn.
test('answerOrder drops an answer older than one already drawn', () => {
  const o = answerOrder();
  const poll = o.issue();
  const rotate = o.issue();
  assert.equal(o.take(rotate), true);
  assert.equal(o.take(poll), false);
});

test('answerOrder draws answers that arrive in the order they were asked', () => {
  const o = answerOrder();
  const a = o.issue();
  const b = o.issue();
  assert.equal(o.take(a), true);
  assert.equal(o.take(b), true);
});

test('answerOrder: a later ask that never answers does not hold an earlier one back', () => {
  const o = answerOrder();
  const a = o.issue();
  o.issue(); // fails, or is dropped for another reason: never taken
  assert.equal(o.take(a), true);
});

test('answerOrder: one answer is drawn once', () => {
  const o = answerOrder();
  const a = o.issue();
  assert.equal(o.take(a), true);
  assert.equal(o.take(a), false);
});

// Review round 2, case 1: the turn drawn is 0, an older ask caught the
// simulator at 1, a newer ask answers 0 first. The newer answer changes
// nothing, but it is recorded, so the older one is dropped when it lands.
test('a newer answer that matches the turn drawn still drops an older one', () => {
  const o = answerOrder();
  const older = o.issue();
  const newer = o.issue();
  const base = { current: 0, frameWanted: false, hasFrame: false, suits: false };
  assert.equal(turnAnswerAction({ ...base, newest: o.take(newer), q: 0 }), 'none');
  assert.equal(turnAnswerAction({ ...base, newest: o.take(older), q: 1 }), 'drop');
});

test('turnAnswerAction: a changed turn with the bezel off sets the turn alone', () => {
  assert.equal(turnAnswerAction({ newest: true, q: 3, current: 0, frameWanted: false, hasFrame: false, suits: true }), 'turn');
  assert.equal(turnAnswerAction({ newest: true, q: 3, current: 0, frameWanted: true, hasFrame: true, suits: false }), 'turn');
});

test('turnAnswerAction: a changed turn with a suited bezel wanted draws the frame', () => {
  assert.equal(turnAnswerAction({ newest: true, q: 1, current: 0, frameWanted: true, hasFrame: true, suits: true }), 'frame');
});

test('turnAnswerAction: no frame drawn yet and one wanted retries it at the same turn', () => {
  assert.equal(turnAnswerAction({ newest: true, q: 0, current: 0, frameWanted: true, hasFrame: false, suits: true }), 'frame');
  assert.equal(turnAnswerAction({ newest: true, q: 0, current: 0, frameWanted: true, hasFrame: true, suits: true }), 'none');
});

// Case 2: an older ask succeeds after a newer one failed. The failure is not
// recorded, so the success is still the newest drawn.
test('a failure is not recorded: an older success still lands after it', () => {
  const o = answerOrder();
  const older = o.issue();
  const newer = o.issue();
  assert.equal(o.fresh(newer), true);
  assert.equal(o.fresh(newer), true, 'fresh does not record');
  assert.equal(o.take(older), true);
});

test('clearsFrameOnFailure: a failure for the target shown, newest, clears', () => {
  assert.equal(clearsFrameOnFailure({ sameTarget: true, fresh: true, err: new Error('frame: 501') }), true);
});

test('clearsFrameOnFailure: a failure for sim A after retargeting to B leaves B alone', () => {
  assert.equal(clearsFrameOnFailure({ sameTarget: false, fresh: true, err: new Error('frame: 500') }), false);
});

test('clearsFrameOnFailure: a failure older than a drawn answer leaves it alone', () => {
  assert.equal(clearsFrameOnFailure({ sameTarget: true, fresh: false, err: new Error('frame: 500') }), false);
});

test('clearsFrameOnFailure: a timeout keeps what is drawn', () => {
  const err = new Error('timed out after 5000ms');
  err.name = 'TimeoutError';
  assert.equal(isTimeout(err), true);
  assert.equal(clearsFrameOnFailure({ sameTarget: true, fresh: true, err }), false);
  assert.equal(isTimeout(new Error('frame: 501')), false);
  assert.equal(isTimeout(undefined), false);
});

// Async: withTimeout is what lets a recheck's busy flag clear when the server
// never answers.
async function atest(name, fn) {
  try { await fn(); console.log(`  PASS ${name}`); }
  catch (err) { failures++; console.log(`  FAIL ${name}\n        ${err.message}`); }
}

// A fetch stand-in that answers only when aborted, the way a hung /api/frame
// does with an AbortSignal.
const hang = (signal) => new Promise((_, reject) => {
  signal.addEventListener('abort', () => reject(signal.reason));
});

await atest('withTimeout rejects a run that never answers, by aborting its signal', async () => {
  const t0 = Date.now();
  await assert.rejects(withTimeout(hang, 30), (err) => isTimeout(err) && /timed out after 30ms/.test(err.message));
  assert.ok(Date.now() - t0 < 1000);
});

await atest('withTimeout returns an answer that comes in time, and leaves the signal unaborted', async () => {
  let seen;
  const v = await withTimeout(async (signal) => { seen = signal; return 7; }, 1000);
  assert.equal(v, 7);
  assert.equal(seen.aborted, false);
});

await atest('withTimeout passes a run\'s own error through', async () => {
  await assert.rejects(withTimeout(async () => { throw new Error('frame: 501'); }, 1000), /frame: 501/);
});

console.log(failures ? `\n${failures} failing` : '\nall passing');
process.exit(failures ? 1 : 0);

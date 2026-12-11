// Whether the device bezel still describes the picture being streamed.
//
// A rotation changes the stream's shape without ending the session, so the
// frame fetched from /api/frame outlives the orientation it was fetched for.
// The server answers /api/frame for the orientation the device is in, so the
// frame that arrives after a rotation does suit the new shape. This covers the
// window before it arrives: the fetch is a round trip and the canvas has
// already changed. The caller drops the bezel on a no, which is what it did
// for the whole of the other orientation before the frame turned at all. It is
// decoration -- nothing about input or decode reads any of it -- and no bezel
// is the state the client starts in anyway.
//
// It is still the only guard on a derived frame, which does not turn. Its
// cutout is an untransformed path anchored along one edge by a dx offset, and
// that anchor means nothing once the axes swap.

// orientationOf names a rectangle's shape. Square is its own case because it
// agrees with both, and calling it one or the other would hide a frame that
// fits perfectly well.
export function orientationOf(w, h) {
  if (w > h) return 'landscape';
  if (w < h) return 'portrait';
  return 'square';
}

function positive(n) {
  return typeof n === 'number' && isFinite(n) && n > 0;
}

// frameSuitsStream answers whether frame's display rect can hold a streamW by
// streamH picture the right way round.
//
// It reads the display rect rather than the outer bezel because the display
// rect is where the canvas is placed; a bezel is free to be squarer than the
// screen inside it.
export function frameSuitsStream(frame, streamW, streamH) {
  if (!frame || !frame.display) return false;
  const d = frame.display;
  if (!positive(d.width) || !positive(d.height)) return false;
  if (!positive(streamW) || !positive(streamH)) return false;

  const want = orientationOf(streamW, streamH);
  const have = orientationOf(d.width, d.height);
  return want === have || want === 'square' || have === 'square';
}

// frameNeedsRecheck answers whether a frame on screen could be describing the
// wrong one of the two landscapes.
//
// A flip from 90 to 270 degrees leaves the stream exactly the shape it was, so
// nothing the video path carries says the bezel has to turn. Only a turned
// skin frame can be wrong this way: a portrait stream has one upright, and a
// derived frame does not turn at all and is hidden in landscape by
// frameSuitsStream. The caller asks the server again while this is true.
export function frameNeedsRecheck(frame, streamW, streamH) {
  if (!frame || frame.source !== 'skin') return false;
  if (!positive(streamW) || !positive(streamH)) return false;
  return orientationOf(streamW, streamH) === 'landscape' && frameSuitsStream(frame, streamW, streamH);
}

// turnedArt describes how to draw a piece of skin art turned a quarter turn
// clockwise, quarters times, keeping the top-left corner of its grid where it
// was.
//
// The element's own box stays the art's natural size, scaled. Skin art is
// authored on the layout's pixel grid (trap 40) and stretching it onto another
// box is exactly what put a punch hole on the outer edge of the bezel, so the
// turn is a transform and never a resize. boxW and boxH are that natural size
// already scaled to the screen, because a CSS translate is in pixels.
//
// Rotating about the top-left corner sweeps the image out of view -- by its
// grid's height on one turn and its grid's width on three -- so each turn
// carries the translate that puts it back. The two terms are different
// numbers, which is the part that looks like a typo and is not.
//
// gridW and gridH are the layout the art is drawn on, and they are what the
// turn pivots on rather than the image. The server turns the display rect
// about the layout's size, and back.webp is larger than its layout -- 1205x2535
// against 1198x2531 on pixel_10, the extra on the right and bottom. Pivoting on
// the image moved its hole 7 art px off the canvas at one turn and 4 at three,
// measured in a browser against emulator-5554. On the grid, the overhang turns
// out past the top or left edge instead, where the wrap clips it the way it
// already clips it on the right and bottom. They default to the box, which is
// right for the mask: it is exactly the display and has no overhang.
export function turnedArt(quarters, boxW, boxH, gridW = boxW, gridH = boxH) {
  const ok = positive(boxW) && positive(boxH) && positive(gridW) && positive(gridH);
  const q = ok ? (((Math.round(quarters) % 4) + 4) % 4) : 0;
  const shift = {
    1: `translate(${gridH}px, 0px)`,
    2: `translate(${gridW}px, ${gridH}px)`,
    3: `translate(0px, ${gridW}px)`,
  }[q];
  return {
    width: boxW,
    height: boxH,
    transform: shift ? `${shift} rotate(${q * 90}deg)` : '',
  };
}

// frameWantedFrom reads the saved `loupe.frame` value: unset means on (the Mac
// app shows the bezel by default), a stored '0' or '1' wins.
export function frameWantedFrom(stored) {
  if (stored === null || stored === undefined) return true;
  return stored === '1';
}

// A simulator turned to landscape keeps streaming its portrait framebuffer,
// with the app drawn sideways inside it: no new SPS, no new stream size, and
// no frame.rotation, because the bezel does not turn either. /api/frame says
// so in contentRotation: how many clockwise quarter turns of the picture and
// the bezel together show the app upright. The server derives it as
// (4 - orientation) % 4 from the simulator's UIDeviceOrientation, so
// landscapeLeft (the device turned counter-clockwise) is 3 and landscapeRight
// is 1.
//
// contentTurnFor is the one gate: only a simulator target takes it. Android
// also sets contentRotation, for an app locked to an orientation the display
// is not in, and the page has always ignored it there; changing that is a
// separate decision, so an Android id answers 0 whatever the frame says.
export function contentTurnFor(frame, targetId) {
  if (!/^sim:/.test(String(targetId || ''))) return 0;
  const q = Number(frame && frame.contentRotation);
  if (!Number.isFinite(q)) return 0;
  return ((Math.round(q) % 4) + 4) % 4;
}

// turnPoint maps a fraction of the stream's picture to a fraction of the box
// it is drawn in once turned q clockwise quarter turns, with y pointing down
// as on the page. One turn sends the picture's top-left to the box's
// top-right: (x, y) -> (1 - y, x). This is the direction CSS rotate(90deg)
// turns, which is how turnedArt draws the picture; unturnPoint and
// unturnVector are its inverse. To turn the other way, change the count
// contentTurnFor returns to (4 - q) % 4: that flips the picture, the pointer
// and the wheel together, where editing one table here would not.
export function turnPoint(q, x, y) {
  switch (((q % 4) + 4) % 4) {
    case 1: return [1 - y, x];
    case 2: return [1 - x, 1 - y];
    case 3: return [y, 1 - x];
    default: return [x, y];
  }
}

// unturnPoint is turnPoint's inverse: a fraction of the turned box back to a
// fraction of the stream's own picture, which the caller scales by the
// stream's width and height to get the device pixels /api/input takes. For a
// simulator those are the portrait framebuffer's, whatever way it is turned.
export function unturnPoint(q, u, v) {
  switch (((q % 4) + 4) % 4) {
    case 1: return [v, 1 - u];
    case 2: return [1 - u, 1 - v];
    case 3: return [1 - v, u];
    default: return [u, v];
  }
}

// unturnVector is unturnPoint without the offset, for a direction rather than
// a place: a wheel's horizontal and vertical amounts, read along the page's
// axes, become amounts along the stream's. 0 - n rather than -n, so a zero
// stays a zero and not a -0.
export function unturnVector(q, h, v) {
  switch (((q % 4) + 4) % 4) {
    case 1: return [v, 0 - h];
    case 2: return [0 - h, 0 - v];
    case 3: return [0 - v, h];
    default: return [h, v];
  }
}

// turnedBox is the size of a w by h box once turned q quarter turns: the sides
// swap on an odd turn.
export function turnedBox(q, w, h) {
  return q % 2 ? { width: h, height: w } : { width: w, height: h };
}

// turnedPlacement is the transform for a node placed at (left, top) inside a
// boxW by boxH box, with its own transform inner, once the whole box is turned
// q clockwise quarter turns about its top-left corner and put back in view
// (turnedArt's turn). The node keeps left and top at 0 and transform-origin
// 0 0, so the offset moves into the transform, between its own turn and the
// box's. CSS applies the right-most function first.
export function turnedPlacement(q, boxW, boxH, left, top, inner = '') {
  const outer = turnedArt(q, boxW, boxH).transform;
  return [outer, `translate(${left}px, ${top}px)`, inner].filter(Boolean).join(' ');
}

// answerOrder keeps a pane's /api/frame answers from going back in time. The
// first load, a rotate event, the 3s frame recheck and the 3s turn recheck
// all ask /api/frame on their own, and their answers can come back in any
// order: a poll sent before a rotate, answering after the rotate's refresh
// was drawn, would put the old turn and the old pointer mapping back. Each
// ask takes a number from issue(). take(n) records an answer and says whether
// it is the newest yet; take it before deciding the answer changes nothing,
// because an answer that matches what is drawn is still the newest word on
// the device, and an older ask answering after it must be dropped. fresh(n)
// asks the same without recording, for a failure: a later ask that fails does
// not hold an earlier answer back.
export function answerOrder() {
  let issued = 0;
  let drawn = 0;
  return {
    issue: () => ++issued,
    fresh: (n) => n > drawn,
    take(n) {
      if (n <= drawn) return false;
      drawn = n;
      return true;
    },
  };
}

// turnAnswerAction decides what the turn recheck does with a simulator's
// /api/frame answer, once take() has said whether it is the newest:
//   'drop'  an older answer than one already recorded;
//   'frame' draw the frame, which carries the turn: the bezel is wanted, the
//           frame suits the stream, and either the turn changed or no frame
//           is drawn yet (a first load that timed out is retried here);
//   'turn'  set the turn alone: the bezel is off or the frame does not suit;
//   'none'  the answer matches what is drawn.
export function turnAnswerAction({ newest, q, current, frameWanted, hasFrame, suits }) {
  if (!newest) return 'drop';
  if (frameWanted && suits && (!hasFrame || q !== current)) return 'frame';
  if (q === current) return 'none';
  return 'turn';
}

// clearsFrameOnFailure says whether a failed /api/frame ask clears the pane's
// frame. Not when the pane shows another target now (the failure is the old
// target's), not when an answer to a later ask was drawn, and not on a
// timeout: a slow answer says nothing about the frame already drawn, and the
// next recheck asks again.
export function clearsFrameOnFailure({ sameTarget, fresh, err }) {
  return sameTarget && fresh && !isTimeout(err);
}

export const isTimeout = (err) => !!err && err.name === 'TimeoutError';

// withTimeout runs run(signal) and aborts it after ms, so a fetch that never
// answers rejects instead of holding a busy flag set for good. The timer is
// cleared however run ends.
export async function withTimeout(run, ms) {
  const ctl = new AbortController();
  const timer = setTimeout(() => {
    const err = new Error(`timed out after ${ms}ms`);
    err.name = 'TimeoutError';
    ctl.abort(err);
  }, ms);
  try {
    return await run(ctl.signal);
  } finally {
    clearTimeout(timer);
  }
}

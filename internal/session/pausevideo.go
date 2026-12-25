package session

import "time"

// videoPause is a viewer's MsgPauseVideo state. The session's mu guards it.
type videoPause struct {
	on bool
	// at is the viewer's track's media count when the pause began, and hidden
	// how many frames the track made during the pauses before it. See
	// ViewerMediaCount.
	at, hidden uint64
	// resumed is when the last pause ended.
	resumed time.Time
}

// ViewerPauseVideo stops sending viewer id frames, or starts again. A client
// asks for it when it has nowhere to draw them but still needs the connection:
// Handset keeps the device the user just left attached, so that a request
// raised there still reaches them, and was sent the whole stream meanwhile.
//
// Everything that is not a picture still goes: init, stats, pongs, events and
// control state. A paused viewer is left out of what is read about links, so
// its silence neither lowers the bitrate nor marks it stuck, and the remote
// encoder is held once every remote viewer is paused.
//
// Resuming resends the picture as ViewerReplay does, whatever its rate limit
// says, since the viewer holds nothing it could go on decoding from.
func (s *Session) ViewerPauseVideo(id uint64, paused bool) {
	s.mu.Lock()
	v, ok := s.viewers[id]
	if !ok || v.pause.on == paused {
		s.mu.Unlock()
		return
	}
	v.pause.on = paused
	if paused {
		v.pause.at = s.mediaCountLocked(v)
	} else {
		v.pause.hidden += s.mediaCountLocked(v) - v.pause.at
		v.pause.resumed = time.Now()
	}
	v.needsKey = true
	v.lastReplay = time.Time{}
	// A frame in flight across the pause would read as queueing.
	v.flow.Reset()
	s.mu.Unlock()

	if !paused {
		s.ViewerReplay(id)
	}
}

// ViewerVideoPaused reports whether viewer id has paused its video.
func (s *Session) ViewerVideoPaused(id uint64) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.viewers[id]
	return ok && v.pause.on
}

// ViewerMediaCount is the media count of the track viewer id is judged on,
// without the frames made while it was paused: those were never its to decode.
func (s *Session) ViewerMediaCount(id uint64) uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.viewers[id]
	if !ok {
		return s.MediaCount()
	}
	if v.pause.on {
		return v.pause.at - v.pause.hidden
	}
	return s.mediaCountLocked(v) - v.pause.hidden
}

// mediaCountLocked is ViewerMediaCount with the paused frames still in it.
// The caller holds mu.
func (s *Session) mediaCountLocked(v *viewer) uint64 {
	if v.passthrough {
		return s.PassthroughMediaCount()
	}
	return s.MediaCount()
}

// watchingSince is when viewer v last started being sent pictures.
func (v *viewer) watchingSince() time.Time {
	if v.pause.resumed.After(v.joined) {
		return v.pause.resumed
	}
	return v.joined
}

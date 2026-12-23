package server

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"somad/internal/audio"
	"somad/internal/channels"
	"somad/internal/client"
	"somad/internal/platform"
	"somad/internal/protocol"
	"somad/internal/state"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHello_Handshake(t *testing.T) {
	s, _ := newTestServer(t, Config{Version: "1.2.3"})
	c := connect(t, s)

	result := c.hello()

	assert.Equal(t, "1.2.3", result.ServerVersion)
	assert.Equal(t, protocol.Version, result.ProtocolVersion)
	assert.NotZero(t, result.PID)
}

func TestHello_ProtocolMismatch(t *testing.T) {
	s, _ := newTestServer(t, Config{})
	c := connect(t, s)

	resp := c.call(protocol.MethodHello, protocol.HelloParams{ProtocolVersion: 999})

	assert.Contains(t, resp.Error, "incompatible protocol version")
}

func TestHello_RequiredBeforeOtherMethods(t *testing.T) {
	s, _ := newTestServer(t, Config{})
	c := connect(t, s)

	resp := c.call(protocol.MethodStatus, nil)

	assert.Contains(t, resp.Error, "hello required")
}

func TestPlay_HappyPath(t *testing.T) {
	s, player := newTestServer(t, Config{})
	c1 := connect(t, s)
	c1.hello()
	c2 := connect(t, s)
	c2.hello()

	// Events are latest-wins, so hold the player back until both clients
	// have seen the connecting snapshot, or the playing one may replace it.
	block := make(chan struct{})
	player.mu.Lock()
	player.blockPlay = block
	player.mu.Unlock()

	respCh := make(chan protocol.Response, 1)
	go func() {
		respCh <- c1.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "groovesalad"})
	}()
	for _, c := range []*tclient{c1, c2} {
		c.waitState("connecting", func(st protocol.PlaybackState) bool {
			return st.Status == protocol.StatusConnecting && st.ChannelID == "groovesalad"
		})
	}
	close(block)

	st := decodeState(t, <-respCh)
	assert.Equal(t, protocol.StatusPlaying, st.Status)
	assert.Equal(t, "groovesalad", st.ChannelID)
	assert.Equal(t, "Groove Salad", st.ChannelTitle)

	for _, c := range []*tclient{c1, c2} {
		c.waitState("playing", func(st protocol.PlaybackState) bool {
			return st.Status == protocol.StatusPlaying && st.ChannelID == "groovesalad"
		})
	}

	player.mu.Lock()
	assert.Equal(t, []string{"http://somafm.com/groovesalad.pls#stream"}, player.playURLs)
	player.mu.Unlock()

	// The played channel is persisted as the last selection.
	st2, err := state.LoadState()
	require.NoError(t, err)
	assert.Equal(t, "groovesalad", st2.LastSelectedChannelID)
}

func TestPlay_SameChannelWhilePlayingIsNoOp(t *testing.T) {
	s, player := newTestServer(t, Config{})
	go s.watchTrackUpdates()
	c := connect(t, s)
	c.hello()

	decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "groovesalad"}))
	player.trackChan <- audio.TrackInfo{Title: "Boards of Canada - Dayvan Cowboy", Gen: player.currentGen()}
	c.waitState("track title", func(st protocol.PlaybackState) bool {
		return st.TrackTitle == "Boards of Canada - Dayvan Cowboy"
	})

	player.mu.Lock()
	urlsBefore := len(player.playURLs)
	player.mu.Unlock()
	genBefore := player.currentGen()

	// Re-issuing play for the channel that is already playing must be a
	// no-op: no new Play call, no reconnect, and the track title survives.
	resp := c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "groovesalad"})
	st := decodeState(t, resp)

	assert.Equal(t, protocol.StatusPlaying, st.Status)
	assert.Equal(t, "groovesalad", st.ChannelID)
	assert.Equal(t, "Boards of Canada - Dayvan Cowboy", st.TrackTitle)

	player.mu.Lock()
	assert.Len(t, player.playURLs, urlsBefore, "Play must not be called again for the current channel")
	player.mu.Unlock()
	assert.Equal(t, genBefore, player.currentGen(), "no new play generation should be started")
}

func TestPlay_UnknownChannel(t *testing.T) {
	s, _ := newTestServer(t, Config{})
	c := connect(t, s)
	c.hello()

	resp := c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "nope"})

	assert.Contains(t, resp.Error, "unknown channel")
	assert.Equal(t, protocol.StatusStopped, s.Snapshot().Status)
}

func TestPlay_NoPlayableStreamDoesNotRetry(t *testing.T) {
	s, _ := newTestServer(t, Config{}) // pinned to MP3-only; see newTestServer

	c := connect(t, s)
	c.hello()

	resp := c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "aacchannel"})

	assert.Contains(t, resp.Error, "no playable stream")
	snap := s.Snapshot()
	assert.Equal(t, protocol.StatusStopped, snap.Status)
	assert.Contains(t, snap.StreamError, "no playable stream")
}

func TestPlay_PrefersAACWhenSupported(t *testing.T) {
	s, player := newTestServer(t, Config{})
	supportedFormats = func() []string { return []string{audio.FormatAAC, audio.FormatMP3} }

	c := connect(t, s)
	c.hello()

	// Both formats available: the AAC playlist wins.
	decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "bothformats"}))

	player.mu.Lock()
	assert.Equal(t, []string{"http://somafm.com/both130.pls#stream"}, player.playURLs)
	assert.Equal(t, []string{audio.FormatAAC}, player.playFormats)
	player.mu.Unlock()
}

func TestPlay_UsesConfiguredQuality(t *testing.T) {
	s, player := newTestServer(t, Config{Quality: "low"}) // pinned to MP3-only; see newTestServer

	c := connect(t, s)
	c.hello()

	decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "bothformats"}))

	player.mu.Lock()
	assert.Equal(t, []string{"http://somafm.com/both-low.pls#stream"}, player.playURLs)
	player.mu.Unlock()
}

func TestPlay_LowerQualityPicksHEAACWhereDecodable(t *testing.T) {
	s, player := newTestServer(t, Config{Quality: "high"})
	supportedFormats = func() []string { return []string{audio.FormatAAC, audio.FormatAACP, audio.FormatMP3} }
	// Shaped like the real catalog: the lower qualities exist only as HE-AAC.
	s.setCatalog(append(testChannels(), channels.Channel{
		ID:    "heaac",
		Title: "HE-AAC",
		Playlists: []channels.Playlist{
			{URL: "http://somafm.com/heaac.pls", Format: "mp3", Quality: "highest"},
			{URL: "http://somafm.com/heaac130.pls", Format: "aac", Quality: "highest"},
			{URL: "http://somafm.com/heaac64.pls", Format: "aacp", Quality: "high"},
			{URL: "http://somafm.com/heaac32.pls", Format: "aacp", Quality: "low"},
		},
	}))

	c := connect(t, s)
	c.hello()
	decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "heaac"}))

	player.mu.Lock()
	assert.Equal(t, []string{"http://somafm.com/heaac64.pls#stream"}, player.playURLs)
	assert.Equal(t, []string{audio.FormatAACP}, player.playFormats)
	player.mu.Unlock()
}

func TestPlay_UnconfiguredQualityStillPrefersHighest(t *testing.T) {
	s, player := newTestServer(t, Config{}) // no quality preference configured

	c := connect(t, s)
	c.hello()

	decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "bothformats"}))

	player.mu.Lock()
	assert.Equal(t, []string{"http://somafm.com/both.pls#stream"}, player.playURLs)
	player.mu.Unlock()
}

func TestPlay_StopDuringFallbackDoesNotStartNextCandidate(t *testing.T) {
	s, player := newTestServer(t, Config{})
	supportedFormats = func() []string { return []string{audio.FormatAAC, audio.FormatMP3} }
	player.mu.Lock()
	// The AAC candidate fails, and while it was "connecting" a Stop arrived:
	// the MP3 fallback must not start stale audio afterwards.
	player.failFormats = map[string]bool{audio.FormatAAC: true}
	player.onPlay = func(format string) {
		if format == audio.FormatAAC {
			s.Stop()
		}
	}
	player.mu.Unlock()

	c := connect(t, s)
	c.hello()

	resp := c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "bothformats"})

	assert.NotEmpty(t, resp.Error, "the superseded play must not report success")
	assert.Equal(t, protocol.StatusStopped, s.Snapshot().Status)
	player.mu.Lock()
	assert.Empty(t, player.playURLs, "no candidate may start after the stop")
	player.mu.Unlock()
}

func TestPlay_StopDuringSucceedingCandidateDoesNotStartAudio(t *testing.T) {
	s, player := newTestServer(t, Config{})
	// A Stop lands after the server's per-candidate guard but before the
	// player commits. The player sees the stop's newer generation and must
	// refuse the late play instead of starting audio under a stopped status.
	player.mu.Lock()
	player.onPlay = func(string) { s.Stop() }
	player.mu.Unlock()

	c := connect(t, s)
	c.hello()

	resp := c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "groovesalad"})

	assert.Equal(t, protocol.ErrSuperseded.Error(), resp.Error, "clients recognize the exact text")
	assert.Equal(t, protocol.StatusStopped, s.Snapshot().Status)
	player.mu.Lock()
	assert.Empty(t, player.playURLs, "no audio may start after the stop")
	assert.False(t, player.playing)
	player.mu.Unlock()
}

func TestPlay_FallsBackToMP3WhenAACFails(t *testing.T) {
	s, player := newTestServer(t, Config{})
	supportedFormats = func() []string { return []string{audio.FormatAAC, audio.FormatMP3} }
	player.mu.Lock()
	player.failFormats = map[string]bool{audio.FormatAAC: true}
	player.mu.Unlock()

	c := connect(t, s)
	c.hello()

	st := decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "bothformats"}))

	assert.Equal(t, protocol.StatusPlaying, st.Status)
	player.mu.Lock()
	assert.Equal(t, []string{"http://somafm.com/both.pls#stream"}, player.playURLs)
	assert.Equal(t, []string{audio.FormatMP3}, player.playFormats)
	player.mu.Unlock()
}

func TestStreamDrop_ReconnectsAndRecovers(t *testing.T) {
	prev := reconnectBaseDelay
	reconnectBaseDelay = time.Millisecond
	defer func() { reconnectBaseDelay = prev }()

	s, player := newTestServer(t, Config{})
	go s.watchPlayerErrors()
	c := connect(t, s)
	c.hello()

	decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "dronezone"}))

	player.errChan <- errors.New("stream read error")

	c.waitState("reconnecting", func(st protocol.PlaybackState) bool {
		return st.Status == protocol.StatusReconnecting && st.ReconnectAttempt == 1
	})
	c.waitState("recovered", func(st protocol.PlaybackState) bool {
		return st.Status == protocol.StatusPlaying && st.ChannelID == "dronezone"
	})
}

func TestStreamDrop_KeepsRetryingUntilRecovery(t *testing.T) {
	prev := reconnectBaseDelay
	reconnectBaseDelay = time.Millisecond
	defer func() { reconnectBaseDelay = prev }()

	s, player := newTestServer(t, Config{})
	go s.watchPlayerErrors()
	c := connect(t, s)
	c.hello()

	decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "dronezone"}))

	// Every reconnect attempt fails at the player during the outage.
	player.setPlayErr(errors.New("connection refused"))
	player.errChan <- errors.New("stream read error")

	// Reconnecting must not give up: well past the old 5-attempt budget it
	// is still trying and still reports the failure.
	const outageAttempts = 8
	var seen protocol.PlaybackState
	for attempt := 1; attempt <= outageAttempts; attempt++ {
		seen = c.waitState("reconnect attempt", func(st protocol.PlaybackState) bool {
			return st.Status == protocol.StatusReconnecting && st.ReconnectAttempt == attempt
		})
	}
	assert.Contains(t, seen.StreamError, "connection refused")

	// The network comes back; the next attempt must recover playback.
	player.setPlayErr(nil)
	c.waitState("recovered", func(st protocol.PlaybackState) bool {
		return st.Status == protocol.StatusPlaying && st.ChannelID == "dronezone"
	})
}

func TestStreamDrop_ChannelGoneFromCatalogStops(t *testing.T) {
	prev := reconnectBaseDelay
	reconnectBaseDelay = time.Millisecond
	defer func() { reconnectBaseDelay = prev }()

	s, player := newTestServer(t, Config{})
	go s.watchPlayerErrors()
	c := connect(t, s)
	c.hello()

	decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "dronezone"}))
	// A catalog refresh drops the channel, then its stream drops too.
	s.setCatalog(slices.DeleteFunc(testChannels(), func(ch channels.Channel) bool { return ch.ID == "dronezone" }))
	player.errChan <- errors.New("stream read error")

	// The reconnect has nothing to connect to: it must stop with the
	// reason shown rather than stay reconnecting forever.
	st := c.waitState("stopped", func(st protocol.PlaybackState) bool {
		return st.Status == protocol.StatusStopped
	})
	assert.Contains(t, st.StreamError, "unknown channel: dronezone")
	time.Sleep(20 * time.Millisecond)
	assert.Equal(t, protocol.StatusStopped, s.Snapshot().Status, "no further reconnect may follow")
}

func TestReconnectDelay_DoublesThenCaps(t *testing.T) {
	assert.Equal(t, 2*time.Second, reconnectDelay(1))
	assert.Equal(t, 4*time.Second, reconnectDelay(2))
	assert.Equal(t, 32*time.Second, reconnectDelay(5))
	assert.Equal(t, reconnectMaxDelay, reconnectDelay(6), "backoff must cap, not keep doubling")
	assert.Equal(t, reconnectMaxDelay, reconnectDelay(1000), "huge attempt counts must not overflow")
}

func TestChannelArtURL_PicksLargestAvailable(t *testing.T) {
	assert.Equal(t, "xl.png", channelArtURL(channels.Channel{
		Image: "small.png", LargeImage: "large.png", XLImage: "xl.png",
	}), "XLImage must win when all three are set")
	assert.Equal(t, "large.png", channelArtURL(channels.Channel{
		Image: "small.png", LargeImage: "large.png",
	}), "LargeImage must win when XLImage is unset")
	assert.Equal(t, "small.png", channelArtURL(channels.Channel{
		Image: "small.png",
	}), "Image is the fallback")
	assert.Equal(t, "", channelArtURL(channels.Channel{}), "no images set")
}

func TestStop_CancelsPendingReconnect(t *testing.T) {
	prev := reconnectBaseDelay
	reconnectBaseDelay = 50 * time.Millisecond
	defer func() { reconnectBaseDelay = prev }()

	s, player := newTestServer(t, Config{})
	go s.watchPlayerErrors()
	c := connect(t, s)
	c.hello()

	decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "dronezone"}))
	player.errChan <- errors.New("stream read error")
	c.waitState("reconnecting", func(st protocol.PlaybackState) bool {
		return st.Status == protocol.StatusReconnecting
	})

	st := decodeState(t, c.call(protocol.MethodStop, nil))
	assert.Equal(t, protocol.StatusStopped, st.Status)
	assert.Empty(t, st.StreamError)

	// The reconnect timer must not fire a new play attempt after stop.
	time.Sleep(3 * reconnectBaseDelay)
	snap := s.Snapshot()
	assert.Equal(t, protocol.StatusStopped, snap.Status)
	player.mu.Lock()
	assert.False(t, player.playing)
	player.mu.Unlock()
}

func TestReconnect_StaleTimerFireDoesNotRestartAfterStop(t *testing.T) {
	prev := reconnectBaseDelay
	reconnectBaseDelay = time.Hour // the timer itself must never fire here
	defer func() { reconnectBaseDelay = prev }()

	s, player := newTestServer(t, Config{})
	go s.watchPlayerErrors()
	c := connect(t, s)
	c.hello()

	decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "dronezone"}))
	player.errChan <- errors.New("stream read error")
	c.waitState("reconnecting", func(st protocol.PlaybackState) bool {
		return st.Status == protocol.StatusReconnecting
	})
	s.mu.Lock()
	gen := s.playGen
	s.mu.Unlock()

	st := decodeState(t, c.call(protocol.MethodStop, nil))
	assert.Equal(t, protocol.StatusStopped, st.Status)

	// The timer's callback that had already passed its stale check when
	// Stop landed: its generation is stale now, so it must not start audio.
	s.reconnectChannel("dronezone", gen)

	snap := s.Snapshot()
	assert.Equal(t, protocol.StatusStopped, snap.Status)
	player.mu.Lock()
	assert.False(t, player.playing, "a stale reconnect must not restart a stopped stream")
	player.mu.Unlock()
}

func TestStopIn_FiresAfterDelayWithoutStoppingNow(t *testing.T) {
	s, player := newTestServer(t, Config{})
	c := connect(t, s)
	c.hello()
	decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "groovesalad"}))

	st := decodeState(t, c.call(protocol.MethodStop, protocol.StopParams{In: "20ms"}))
	assert.Equal(t, protocol.StatusPlaying, st.Status, "arming a sleep timer must not stop playback now")
	assert.NotEmpty(t, st.StopAt)

	c.waitState("sleep timer stopped playback", func(st protocol.PlaybackState) bool {
		return st.Status == protocol.StatusStopped
	})
	player.mu.Lock()
	assert.False(t, player.playing)
	player.mu.Unlock()
}

// suspendPastSleepTimer leaves the server as a suspend that outlasted its
// sleep timer does: the timer still has its time to run, since timers stand
// still while the machine sleeps, but the time it was set for has passed.
func suspendPastSleepTimer(s *Server) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopAt = time.Now().Add(-time.Minute).Round(0)
}

func TestStopIn_PastItsTimeAtAReconnectStopsInsteadOfReconnecting(t *testing.T) {
	s, player := newTestServer(t, Config{})
	drop, reconnect := manualReconnects(t, s, "dronezone")
	_, err := s.Play("dronezone")
	require.NoError(t, err)
	s.StopIn(time.Hour)

	// The lid closes, and opens again after the hour: the stream is gone.
	suspendPastSleepTimer(s)
	drop()
	reconnect()

	snap := s.Snapshot()
	assert.Equal(t, protocol.StatusStopped, snap.Status, "the music must not come back after the time shown")
	assert.Empty(t, snap.StopAt)
	assert.Len(t, player.attemptedURLs(), 1, "no reconnect")
}

func TestStopIn_GoesByTheWallClockWhileItWaits(t *testing.T) {
	prev := sleepTimerCheck
	sleepTimerCheck = 10 * time.Millisecond
	t.Cleanup(func() { sleepTimerCheck = prev })
	s, _ := newTestServer(t, Config{})
	c := connect(t, s)
	c.hello()
	decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "groovesalad"}))
	decodeState(t, c.call(protocol.MethodStop, protocol.StopParams{In: "1h"}))

	// A suspend the stream survived, so that nothing reconnects: the timer
	// has to notice by itself that its time has passed.
	suspendPastSleepTimer(s)

	c.waitState("stopped by the sleep timer", func(st protocol.PlaybackState) bool {
		return st.Status == protocol.StatusStopped
	})
}

func TestStopIn_LongTimerKeepsWaiting(t *testing.T) {
	prev := sleepTimerCheck
	sleepTimerCheck = 5 * time.Millisecond
	t.Cleanup(func() { sleepTimerCheck = prev })
	s, _ := newTestServer(t, Config{})
	_, err := s.Play("groovesalad")
	require.NoError(t, err)

	// Longer than the interval between looks at the clock: none of them
	// may stop playback early, and the stop still comes at its time.
	s.StopIn(60 * time.Millisecond)
	time.Sleep(30 * time.Millisecond)
	assert.Equal(t, protocol.StatusPlaying, s.Snapshot().Status)
	require.Eventually(t, func() bool { return s.Snapshot().Status == protocol.StatusStopped },
		2*time.Second, 5*time.Millisecond)
}

func TestStopIn_ExplicitStopCancelsPendingTimer(t *testing.T) {
	s, _ := newTestServer(t, Config{})
	c := connect(t, s)
	c.hello()
	decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "groovesalad"}))
	decodeState(t, c.call(protocol.MethodStop, protocol.StopParams{In: "30ms"}))

	st := decodeState(t, c.call(protocol.MethodStop, nil))
	assert.Equal(t, protocol.StatusStopped, st.Status)
	assert.Empty(t, st.StopAt)

	// The canceled timer must not stop a session started after it.
	decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "groovesalad"}))
	time.Sleep(80 * time.Millisecond)
	snap := s.Snapshot()
	assert.Equal(t, protocol.StatusPlaying, snap.Status, "a stale timer must not stop the new session")
}

func TestStopIn_NewInReplacesPendingTimer(t *testing.T) {
	s, _ := newTestServer(t, Config{})
	c := connect(t, s)
	c.hello()
	decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "groovesalad"}))

	decodeState(t, c.call(protocol.MethodStop, protocol.StopParams{In: "20ms"}))
	st := decodeState(t, c.call(protocol.MethodStop, protocol.StopParams{In: "150ms"}))
	assert.NotEmpty(t, st.StopAt)

	// The replaced (shorter) timer must not fire.
	time.Sleep(60 * time.Millisecond)
	snap := s.Snapshot()
	assert.Equal(t, protocol.StatusPlaying, snap.Status, "the replaced timer must not stop playback")

	c.waitState("replacement timer stopped playback", func(st protocol.PlaybackState) bool {
		return st.Status == protocol.StatusStopped
	})
}

func TestStopCancel_DropsPendingTimerWithoutStopping(t *testing.T) {
	s, _ := newTestServer(t, Config{})
	c := connect(t, s)
	c.hello()
	decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "groovesalad"}))
	decodeState(t, c.call(protocol.MethodStop, protocol.StopParams{In: "20ms"}))

	st := decodeState(t, c.call(protocol.MethodStop, protocol.StopParams{Cancel: true}))
	assert.Equal(t, protocol.StatusPlaying, st.Status, "cancel must not stop playback")
	assert.Empty(t, st.StopAt)

	time.Sleep(60 * time.Millisecond)
	snap := s.Snapshot()
	assert.Equal(t, protocol.StatusPlaying, snap.Status, "the canceled timer must not fire")
}

func TestStopCancel_NoPendingTimerIsANoOp(t *testing.T) {
	s, _ := newTestServer(t, Config{})
	c := connect(t, s)
	c.hello()

	st := decodeState(t, c.call(protocol.MethodStop, protocol.StopParams{Cancel: true}))
	assert.Empty(t, st.StopAt)
}

func TestStopIn_RejectsNonPositiveDuration(t *testing.T) {
	s, player := newTestServer(t, Config{})
	c := connect(t, s)
	c.hello()
	decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "groovesalad"}))

	for _, in := range []string{"0", "0s", "-5m"} {
		t.Run(in, func(t *testing.T) {
			resp := c.call(protocol.MethodStop, protocol.StopParams{In: in})
			require.NotEmpty(t, resp.Error)
			assert.Contains(t, resp.Error, "must be positive")
		})
	}

	// None of the rejected requests must have armed a timer or stopped playback.
	snap := s.Snapshot()
	assert.Equal(t, protocol.StatusPlaying, snap.Status)
	assert.Empty(t, snap.StopAt)
	player.mu.Lock()
	assert.True(t, player.playing)
	player.mu.Unlock()
}

func TestShutdown_CancelsPendingStopTimer(t *testing.T) {
	s, player := newTestServer(t, Config{})
	c := connect(t, s)
	c.hello()
	decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "groovesalad"}))
	decodeState(t, c.call(protocol.MethodStop, protocol.StopParams{In: time.Minute.String()}))

	s.Shutdown()
	select {
	case <-s.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not complete")
	}
	player.mu.Lock()
	assert.False(t, player.playing)
	player.mu.Unlock()
	// The main assertion is implicit: with the race detector enabled, a
	// pending timer not canceled by Shutdown would fire on a torn-down
	// server and race with (or panic on) reused test state.
}

func TestPlay_SupersededByNewerPlay(t *testing.T) {
	s, player := newTestServer(t, Config{})
	c := connect(t, s)
	c.hello()

	// First play blocks inside the player until released.
	block := make(chan struct{})
	player.mu.Lock()
	player.blockPlay = block
	player.mu.Unlock()

	firstDone := make(chan protocol.PlaybackState, 1)
	go func() {
		snap, _ := s.Play("groovesalad")
		firstDone <- snap
	}()

	// Wait until the first play is connecting, then supersede it.
	c.waitState("first connecting", func(st protocol.PlaybackState) bool {
		return st.Status == protocol.StatusConnecting && st.ChannelID == "groovesalad"
	})
	player.mu.Lock()
	player.blockPlay = nil
	player.mu.Unlock()

	snap, err := s.Play("dronezone")
	require.NoError(t, err)
	assert.Equal(t, "dronezone", snap.ChannelID)

	close(block)
	first := <-firstDone
	// The superseded play must not have overwritten the newer state.
	assert.Equal(t, "dronezone", first.ChannelID)
	assert.Equal(t, "dronezone", s.Snapshot().ChannelID)
}

func TestPlayRelative_NextPrevAndWrap(t *testing.T) {
	s, _ := newTestServer(t, Config{})
	c := connect(t, s)
	c.hello()

	// Catalog order: groovesalad, dronezone, bothformats, aacchannel (no
	// favorites).
	decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "groovesalad"}))

	st := decodeState(t, c.call(protocol.MethodPlayRelative, protocol.PlayRelativeParams{Delta: 1}))
	assert.Equal(t, "dronezone", st.ChannelID)

	st = decodeState(t, c.call(protocol.MethodPlayRelative, protocol.PlayRelativeParams{Delta: -1}))
	assert.Equal(t, "groovesalad", st.ChannelID)

	// Wraps around backwards to the end of the catalog; the AAC-only channel
	// there cannot play (tests pin MP3-only), which also proves the wrap
	// targeted it.
	resp := c.call(protocol.MethodPlayRelative, protocol.PlayRelativeParams{Delta: -1})
	assert.Contains(t, resp.Error, "no playable stream for AAC Only")
}

func TestPlayRelative_FromStoppedUsesLastPlayed(t *testing.T) {
	s, _ := newTestServer(t, Config{State: &state.State{LastSelectedChannelID: "dronezone"}})
	c := connect(t, s)
	c.hello()

	st := decodeState(t, c.call(protocol.MethodPlayRelative, protocol.PlayRelativeParams{Delta: -1}))

	assert.Equal(t, "groovesalad", st.ChannelID)
	assert.Equal(t, protocol.StatusPlaying, st.Status)
}

func TestRelativeChannelID(t *testing.T) {
	s, _ := newTestServer(t, Config{})
	// Catalog order: groovesalad, dronezone, bothformats, aacchannel.
	tests := []struct {
		name    string
		current string
		delta   int
		want    string
	}{
		{"current channel", "dronezone", 0, "dronezone"},
		{"next", "dronezone", 1, "bothformats"},
		{"wraps forwards", "aacchannel", 1, "groovesalad"},
		{"wraps backwards", "groovesalad", -1, "aacchannel"},
		{"wraps more than once", "groovesalad", -9, "aacchannel"},
		{"unknown current counts from the top", "gone", 1, "dronezone"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.channelID = tt.current
			assert.Equal(t, tt.want, s.relativeChannelIDLocked(tt.delta))
		})
	}

	s.setCatalog(nil)
	_, err := s.PlayRelative(1)
	require.EqualError(t, err, "no channels loaded")
	_, err = s.PlayCurrent()
	require.EqualError(t, err, "no channels loaded")
}

func TestPlayPause_TogglesBetweenPlayingAndStopped(t *testing.T) {
	s, _ := newTestServer(t, Config{})
	c := connect(t, s)
	c.hello()

	decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "groovesalad"}))

	st := decodeState(t, c.call(protocol.MethodPlayPause, nil))
	assert.Equal(t, protocol.StatusStopped, st.Status)

	// Unpause reconnects to the same channel.
	st = decodeState(t, c.call(protocol.MethodPlayPause, nil))
	assert.Equal(t, protocol.StatusPlaying, st.Status)
	assert.Equal(t, "groovesalad", st.ChannelID)
}

func TestPlayPause_FromStoppedPlaysLastPlayed(t *testing.T) {
	s, _ := newTestServer(t, Config{State: &state.State{LastSelectedChannelID: "dronezone"}})
	c := connect(t, s)
	c.hello()

	st := decodeState(t, c.call(protocol.MethodPlayPause, nil))

	assert.Equal(t, protocol.StatusPlaying, st.Status)
	assert.Equal(t, "dronezone", st.ChannelID)
}

func TestSetVolume_ClampsAndPersists(t *testing.T) {
	s, player := newTestServer(t, Config{})
	c := connect(t, s)
	c.hello()

	st := decodeState(t, c.call(protocol.MethodSetVolume, protocol.SetVolumeParams{Volume: 1.7}))
	assert.InDelta(t, 1.0, st.Volume, 1e-9)

	st = decodeState(t, c.call(protocol.MethodSetVolume, protocol.SetVolumeParams{Volume: 0.4}))
	assert.InDelta(t, 0.4, st.Volume, 1e-9)
	assert.InDelta(t, 0.4, player.Volume(), 1e-9)

	persisted, err := state.LoadState()
	require.NoError(t, err)
	assert.InDelta(t, 0.4, persisted.GetVolume(), 1e-9)
}

func TestSnapshot_RevisionGrowsWithTheState(t *testing.T) {
	s, _ := newTestServer(t, Config{})

	first := s.Snapshot()
	require.NotZero(t, first.Revision, "0 is what a daemon without revisions sends")
	assert.Equal(t, first.Revision, s.Snapshot().Revision, "the same state keeps its revision")

	quieter := s.SetVolume(0.5)
	assert.Greater(t, quieter.Revision, first.Revision)
	playing, err := s.Play("groovesalad")
	require.NoError(t, err)
	assert.Greater(t, playing.Revision, quieter.Revision)
	assert.Equal(t, playing, s.Snapshot())
	stopped := s.Stop()
	assert.Greater(t, stopped.Revision, playing.Revision)
}

// A volume change answers only once it is saved. A title change broadcast
// meanwhile reaches the client first, and the reply that follows shows the
// state before it: its revision has to say so.
func TestSetVolume_ReplyOvertakenByAnEventHasTheOlderRevision(t *testing.T) {
	s, player := newTestServer(t, Config{})
	var block atomic.Bool
	saving, release := make(chan struct{}, 1), make(chan struct{})
	s.persist = func(*state.State) error {
		if block.Load() {
			saving <- struct{}{}
			<-release
		}
		return nil
	}
	go s.watchTrackUpdates()
	c := connect(t, s)
	c.hello()
	decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "groovesalad"}))
	player.trackChan <- audio.TrackInfo{Title: "Old - Song", Gen: player.currentGen()}
	c.waitState("old title", func(st protocol.PlaybackState) bool { return st.TrackTitle == "Old - Song" })

	block.Store(true)
	reply := make(chan protocol.Response, 1)
	go func() { reply <- c.call(protocol.MethodSetVolume, protocol.SetVolumeParams{Volume: 0.5}) }()
	<-saving // the volume is set and broadcast; the reply waits for the save
	player.trackChan <- audio.TrackInfo{Title: "New - Song", Gen: player.currentGen()}
	event := c.waitState("new title", func(st protocol.PlaybackState) bool { return st.TrackTitle == "New - Song" })
	close(release)
	answer := decodeState(t, <-reply)

	assert.Equal(t, "Old - Song", answer.TrackTitle, "the reply shows the state the request left")
	assert.Less(t, answer.Revision, event.Revision, "so it must be told apart from the newer event")
}

// A favorite toggle answers only once it is saved, like a volume change.
// The event for another client's toggle made meanwhile reaches a client
// first, so the reply has to show that toggle too, or the client would be
// left with the list from before it.
func TestToggleFavorite_ReplyOvertakenByAnotherToggleShowsBoth(t *testing.T) {
	s, _ := newTestServer(t, Config{})
	var block atomic.Bool
	saving, release := make(chan struct{}, 1), make(chan struct{})
	s.persist = func(*state.State) error {
		if block.Swap(false) {
			saving <- struct{}{}
			<-release
		}
		return nil
	}
	c := connect(t, s)
	c.hello()

	block.Store(true)
	first := make(chan []string, 1)
	go func() {
		favorites, err := s.ToggleFavorite("dronezone")
		assert.NoError(t, err)
		first <- favorites
	}()
	<-saving // the toggle is made and broadcast; its reply waits for the save

	second := make(chan struct{})
	go func() {
		defer close(second)
		_, err := s.ToggleFavorite("groovesalad") // another client's
		assert.NoError(t, err)
	}()
	for len(c.waitChannels("both toggles broadcast").Favorites) < 2 {
	}
	close(release)

	assert.ElementsMatch(t, []string{"dronezone", "groovesalad"}, <-first)
	<-second
}

// TestSetVolume_NonFiniteIsClamped covers MPRIS, whose D-Bus doubles can
// carry NaN and infinities (JSON cannot): NaN fails every comparison, and
// unclamped it broke encoding every state event and the state file.
func TestSetVolume_NonFiniteIsClamped(t *testing.T) {
	s, player := newTestServer(t, Config{})
	c := connect(t, s)
	c.hello()

	for _, tc := range []struct {
		in, want float64
	}{
		{math.NaN(), 0},
		{math.Inf(1), 1},
		{math.Inf(-1), 0},
	} {
		snap := s.SetVolume(tc.in)
		assert.Equal(t, tc.want, snap.Volume, "volume %v", tc.in)
		assert.Equal(t, tc.want, player.Volume(), "volume %v", tc.in)
		c.waitState("state event still encodes", func(st protocol.PlaybackState) bool { return st.Volume == tc.want })
	}

	persisted, err := state.LoadState()
	require.NoError(t, err)
	assert.Zero(t, persisted.GetVolume())
}

func TestToggleMute_MutesAndRestores(t *testing.T) {
	s, player := newTestServer(t, Config{State: &state.State{}})
	c := connect(t, s)
	c.hello()

	decodeState(t, c.call(protocol.MethodSetVolume, protocol.SetVolumeParams{Volume: 0.6}))

	st := decodeState(t, c.call(protocol.MethodToggleMute, nil))
	assert.Zero(t, st.Volume)
	assert.Zero(t, player.Volume())

	persisted, err := state.LoadState()
	require.NoError(t, err)
	assert.Zero(t, persisted.GetVolume())
	require.NotNil(t, persisted.PreMuteVolume)
	assert.InDelta(t, 0.6, *persisted.PreMuteVolume, 1e-9)

	st = decodeState(t, c.call(protocol.MethodToggleMute, nil))
	assert.InDelta(t, 0.6, st.Volume, 1e-9)
	assert.InDelta(t, 0.6, player.Volume(), 1e-9)

	persisted, err = state.LoadState()
	require.NoError(t, err)
	assert.InDelta(t, 0.6, persisted.GetVolume(), 1e-9)
	assert.Nil(t, persisted.PreMuteVolume, "unmuting clears the remembered level")
}

func TestToggleMute_NoStoredLevelRestoresDefault(t *testing.T) {
	s, player := newTestServer(t, Config{State: &state.State{Volume: floatPtr(0)}})
	c := connect(t, s)
	c.hello()

	st := decodeState(t, c.call(protocol.MethodToggleMute, nil))
	assert.InDelta(t, 1.0, st.Volume, 1e-9)
	assert.InDelta(t, 1.0, player.Volume(), 1e-9)
}

func TestToggleMute_ExplicitVolumeClearsPreMuteLevel(t *testing.T) {
	s, _ := newTestServer(t, Config{State: &state.State{}})
	c := connect(t, s)
	c.hello()

	decodeState(t, c.call(protocol.MethodSetVolume, protocol.SetVolumeParams{Volume: 0.6}))
	decodeState(t, c.call(protocol.MethodToggleMute, nil)) // mutes, remembers 0.6
	decodeState(t, c.call(protocol.MethodSetVolume, protocol.SetVolumeParams{Volume: 0.3}))

	// Muted again from an explicit, unrelated level: the old 0.6 must not
	// resurface.
	st := decodeState(t, c.call(protocol.MethodToggleMute, nil))
	assert.Zero(t, st.Volume)
	st = decodeState(t, c.call(protocol.MethodToggleMute, nil))
	assert.InDelta(t, 0.3, st.Volume, 1e-9)
}

func floatPtr(v float64) *float64 { return &v }

func TestToggleFavorite_PersistsAndBroadcasts(t *testing.T) {
	s, _ := newTestServer(t, Config{})
	c := connect(t, s)
	c.hello()

	resp := c.call(protocol.MethodToggleFavorite, protocol.ToggleFavoriteParams{ChannelID: "dronezone"})
	require.Empty(t, resp.Error)
	var result protocol.FavoritesResult
	require.NoError(t, json.Unmarshal(resp.Result, &result))
	assert.Equal(t, []string{"dronezone"}, result.Favorites)

	payload := c.waitChannels("after toggle")
	assert.Equal(t, []string{"dronezone"}, payload.Favorites)
	// Catalog is re-sorted favorites-first.
	require.NotEmpty(t, payload.Channels)
	assert.Equal(t, "dronezone", payload.Channels[0].ID)

	persisted, err := state.LoadState()
	require.NoError(t, err)
	assert.Equal(t, []string{"dronezone"}, persisted.FavoriteChannelIDs)
}

func TestToggleFavorite_UnfavoriteRestoresCatalogOrder(t *testing.T) {
	s, _ := newTestServer(t, Config{})
	channelIDs := func() []string {
		chs := s.ChannelsPayload().Channels
		ids := make([]string, 0, len(chs))
		for _, ch := range chs {
			ids = append(ids, ch.ID)
		}
		return ids
	}
	original := channelIDs()

	_, err := s.ToggleFavorite("bothformats")
	require.NoError(t, err)
	assert.Equal(t, "bothformats", channelIDs()[0])

	_, err = s.ToggleFavorite("bothformats")
	require.NoError(t, err)
	assert.Equal(t, original, channelIDs(), "unfavoriting must put the channel back where the catalog has it")
}

func TestToggleFavorite_UnknownChannel(t *testing.T) {
	s, _ := newTestServer(t, Config{})
	c := connect(t, s)
	c.hello()

	resp := c.call(protocol.MethodToggleFavorite, protocol.ToggleFavoriteParams{ChannelID: "nope"})

	assert.Contains(t, resp.Error, "unknown channel")
	persisted, err := state.LoadState()
	require.NoError(t, err)
	assert.Empty(t, persisted.FavoriteChannelIDs)
}

// TestToggleFavorite_ViaCommandSender covers the tray's Favorite toggle path:
// a ToggleFavoriteMsg through the MPRIS/tray command router must flip the
// flag just like the wire-protocol method. The router handles it on its own
// goroutine, so the assertions poll.
func TestToggleFavorite_ViaCommandSender(t *testing.T) {
	s, _ := newTestServer(t, Config{})
	sender := mprisSender{s}

	sender.Send(platform.ToggleFavoriteMsg{ID: "dronezone"})
	assert.Eventually(t, func() bool {
		return slices.Equal(s.ChannelsPayload().Favorites, []string{"dronezone"})
	}, time.Second, 5*time.Millisecond, "channel was not favorited")

	sender.Send(platform.ToggleFavoriteMsg{ID: "dronezone"})
	assert.Eventually(t, func() bool {
		return len(s.ChannelsPayload().Favorites) == 0
	}, time.Second, 5*time.Millisecond, "channel was not unfavorited")
}

// TestQuit_ViaCommandSender covers the MPRIS Quit action: it must shut the
// server down like the tray's Quit item, not be a dead menu entry.
func TestQuit_ViaCommandSender(t *testing.T) {
	s, _ := newTestServer(t, Config{})

	mprisSender{s}.Send(platform.MPRISQuitMsg{})

	select {
	case <-s.Done():
	case <-time.After(time.Second):
		t.Fatal("MPRIS Quit did not shut the server down")
	}
}

// TestToggleFavorite_ConcurrentReadIsRaceFree guards the favorites slice
// handed to clients: ChannelsPayload/ToggleFavorite return values are marshaled
// after the server lock is released, while ToggleFavorite mutates the backing
// slice in place under the lock. Run under -race, this fails if either path
// stops returning a copy.
func TestToggleFavorite_ConcurrentReadIsRaceFree(t *testing.T) {
	s, _ := newTestServer(t, Config{})
	// This test hammers ToggleFavorite thousands of times to exercise the
	// slice-copy race; the disk write on each call is irrelevant here and
	// would otherwise dominate the runtime with fsyncs.
	s.persist = func(*state.State) error { return nil }

	var wg sync.WaitGroup
	stop := make(chan struct{})

	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			_, _ = json.Marshal(s.ChannelsPayload())
		}
	})

	wg.Go(func() {
		defer close(stop)
		for range 2000 {
			favorites, err := s.ToggleFavorite("dronezone")
			require.NoError(t, err)
			_, _ = json.Marshal(favorites)
			_, err = s.ToggleFavorite("groovesalad")
			require.NoError(t, err)
		}
	})

	wg.Wait()
}

// TestSaveState_DropsStaleWrites verifies that a save carrying an older
// mutation sequence never clobbers the state written by a newer one, even when
// the saves arrive out of order (as concurrent callers may deliver them).
func TestSaveState_DropsStaleWrites(t *testing.T) {
	s, _ := newTestServer(t, Config{})

	var mu sync.Mutex
	var last string
	s.persist = func(st *state.State) error {
		mu.Lock()
		defer mu.Unlock()
		last = st.LastSelectedChannelID
		return nil
	}

	newer := &state.State{LastSelectedChannelID: "newer"}
	older := &state.State{LastSelectedChannelID: "older"}

	// The newer mutation (seq 2) reaches disk first; the older one (seq 1)
	// arrives late and must be dropped rather than overwrite it.
	s.saveState(2, newer)
	s.saveState(1, older)

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, "newer", last, "stale save clobbered newer state")
}

// TestSaveState_FailedSaveRetriedAtShutdown verifies that a persist failure
// with no further mutation does not lose the state: the failed save is kept
// dirty and flushed when the server shuts down.
func TestSaveState_FailedSaveRetriedAtShutdown(t *testing.T) {
	s, _ := newTestServer(t, Config{})

	var mu sync.Mutex
	var fail bool
	var saved []string
	s.persist = func(st *state.State) error {
		mu.Lock()
		defer mu.Unlock()
		if fail {
			return errors.New("disk full")
		}
		saved = append(saved, st.LastSelectedChannelID)
		return nil
	}

	mu.Lock()
	fail = true
	mu.Unlock()
	s.saveState(1, &state.State{LastSelectedChannelID: "lost-unless-retried"})

	mu.Lock()
	fail = false
	mu.Unlock()
	s.Shutdown()

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{"lost-unless-retried"}, saved)
}

// TestSaveState_SuccessfulSaveClearsDirty verifies a newer successful save
// supersedes an earlier failed one, so shutdown does not resurrect old state.
func TestSaveState_SuccessfulSaveClearsDirty(t *testing.T) {
	s, _ := newTestServer(t, Config{})

	var mu sync.Mutex
	var saved []string
	s.persist = func(st *state.State) error {
		mu.Lock()
		defer mu.Unlock()
		if st.LastSelectedChannelID == "failing" {
			return errors.New("disk full")
		}
		saved = append(saved, st.LastSelectedChannelID)
		return nil
	}

	s.saveState(1, &state.State{LastSelectedChannelID: "failing"})
	s.saveState(2, &state.State{LastSelectedChannelID: "newer"})
	s.Shutdown()

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{"newer"}, saved, "shutdown must not replay a superseded failed save")
}

func TestTrackUpdate_BroadcastsTitle(t *testing.T) {
	s, player := newTestServer(t, Config{})
	go s.watchTrackUpdates()
	c := connect(t, s)
	c.hello()

	decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "groovesalad"}))
	player.trackChan <- audio.TrackInfo{Title: "Boards of Canada - Dayvan Cowboy", Gen: player.currentGen()}

	st := c.waitState("track title", func(st protocol.PlaybackState) bool {
		return st.TrackTitle == "Boards of Canada - Dayvan Cowboy"
	})
	assert.Equal(t, protocol.StatusPlaying, st.Status)
}

func TestTrackUpdate_StaleGenerationIsDropped(t *testing.T) {
	s, player := newTestServer(t, Config{})
	go s.watchTrackUpdates()
	c := connect(t, s)
	c.hello()

	decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "groovesalad"}))
	decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "dronezone"}))
	gen := player.currentGen()
	// The previous channel's stream is still fading out and delivers a
	// title; it must not show up under the new channel.
	player.trackChan <- audio.TrackInfo{Title: "Stale Title", Gen: gen - 1}
	player.trackChan <- audio.TrackInfo{Title: "Fresh Title", Gen: gen}

	st := c.waitState("fresh title", func(st protocol.PlaybackState) bool {
		require.NotEqual(t, "Stale Title", st.TrackTitle, "title from the old session leaked")
		return st.TrackTitle == "Fresh Title"
	})
	assert.Equal(t, "dronezone", st.ChannelID)
}

func TestTrackUpdate_NotifiesWithSplitArtistAndTitle(t *testing.T) {
	type notification struct{ title, body string }
	notified := make(chan notification, 4)
	s, player := newTestServer(t, Config{
		Notify: true,
		Notifier: func(title, body string) {
			notified <- notification{title: title, body: body}
		},
	})
	go s.watchTrackUpdates()
	c := connect(t, s)
	c.hello()

	decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "groovesalad"}))
	player.trackChan <- audio.TrackInfo{Title: "Boards of Canada - Dayvan Cowboy", Gen: player.currentGen()}

	select {
	case got := <-notified:
		assert.Equal(t, "Dayvan Cowboy", got.title)
		assert.Equal(t, "Boards of Canada · Groove Salad", got.body)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the notifier to be called")
	}
}

func TestTrackUpdate_NotifiesWithChannelOnlyWhenTitleHasNoArtist(t *testing.T) {
	type notification struct{ title, body string }
	notified := make(chan notification, 4)
	s, player := newTestServer(t, Config{
		Notify: true,
		Notifier: func(title, body string) {
			notified <- notification{title: title, body: body}
		},
	})
	go s.watchTrackUpdates()
	c := connect(t, s)
	c.hello()

	decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "groovesalad"}))
	player.trackChan <- audio.TrackInfo{Title: "Ambient Soundscape", Gen: player.currentGen()}

	select {
	case got := <-notified:
		assert.Equal(t, "Ambient Soundscape", got.title)
		assert.Equal(t, "Groove Salad", got.body, "no artist to split off, so the body is just the channel")
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the notifier to be called")
	}
}

func TestTrackUpdate_NoNotificationWhenDisabled(t *testing.T) {
	s, player := newTestServer(t, Config{
		// Notify defaults to false; the notifier must never run even though
		// one is configured, matching the opt-in requirement.
		Notifier: func(title, body string) {
			t.Errorf("notifier must not be called when server.notify is disabled, got %q / %q", title, body)
		},
	})
	go s.watchTrackUpdates()
	c := connect(t, s)
	c.hello()

	decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "groovesalad"}))
	player.trackChan <- audio.TrackInfo{Title: "Boards of Canada - Dayvan Cowboy", Gen: player.currentGen()}

	c.waitState("track title", func(st protocol.PlaybackState) bool {
		return st.TrackTitle == "Boards of Canada - Dayvan Cowboy"
	})
}

func TestStreamError_FromOldGenerationIsIgnored(t *testing.T) {
	s, player := newTestServer(t, Config{})
	go s.watchPlayerErrors()
	c := connect(t, s)
	c.hello()

	decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "groovesalad"}))
	decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "dronezone"}))
	gen := player.currentGen()

	// The old session fails during the crossfade: the new one must keep
	// playing.
	player.errChan <- &audio.StreamError{Gen: gen - 1, Err: errors.New("stream read error")}
	time.Sleep(20 * time.Millisecond)
	snap := s.Snapshot()
	assert.Equal(t, protocol.StatusPlaying, snap.Status)
	assert.Equal(t, "dronezone", snap.ChannelID)
	player.mu.Lock()
	assert.True(t, player.playing)
	player.mu.Unlock()

	// Its own generation's error does take the session down.
	player.errChan <- &audio.StreamError{Gen: gen, Err: errors.New("stream read error")}
	c.waitState("reconnecting", func(st protocol.PlaybackState) bool {
		return st.Status == protocol.StatusReconnecting
	})
}

// reportDuringConnect makes every Play on player first run report (under
// the server's current generation), the way a report from the session the
// player just committed lands while the server still says connecting.
func reportDuringConnect(s *Server, player *mockPlayer, report func(gen uint64)) {
	player.mu.Lock()
	defer player.mu.Unlock()
	player.onPlay = func(string) {
		s.mu.Lock()
		gen := s.playGen
		s.mu.Unlock()
		report(gen)
	}
}

func TestStreamError_WhileConnectingIsNotLost(t *testing.T) {
	prev := reconnectBaseDelay
	reconnectBaseDelay = time.Hour // the retry itself is not under test
	defer func() { reconnectBaseDelay = prev }()

	s, player := newTestServer(t, Config{})
	reportDuringConnect(s, player, func(gen uint64) {
		s.handleStreamError(&audio.StreamError{Gen: gen, Err: errors.New("stream ended unexpectedly")})
	})
	c := connect(t, s)
	c.hello()

	resp := c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "dronezone"})

	assert.Contains(t, resp.Error, "stream ended unexpectedly")
	snap := s.Snapshot()
	assert.Equal(t, protocol.StatusReconnecting, snap.Status, "a stream that died before the commit must not show as playing")
	assert.Contains(t, snap.StreamError, "stream ended unexpectedly")
	player.mu.Lock()
	assert.False(t, player.playing, "the failed session must be released")
	player.onPlay = nil
	player.mu.Unlock()

	// Playing the same channel again is a real retry, not a no-op.
	st := decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "dronezone"}))
	assert.Equal(t, protocol.StatusPlaying, st.Status)
	assert.Empty(t, st.StreamError)
}

func TestTrackUpdate_WhileConnectingIsPublishedOnCommit(t *testing.T) {
	s, player := newTestServer(t, Config{})
	reportDuringConnect(s, player, func(gen uint64) {
		s.handleTrackUpdate(audio.TrackInfo{Title: "Stale Title", Gen: gen - 1})
		s.handleTrackUpdate(audio.TrackInfo{Title: "Boards of Canada - Dayvan Cowboy", Gen: gen})
	})
	c := connect(t, s)
	c.hello()

	st := decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "groovesalad"}))

	assert.Equal(t, protocol.StatusPlaying, st.Status)
	assert.Equal(t, "Boards of Canada - Dayvan Cowboy", st.TrackTitle)
	history := s.History("", 0)
	require.Len(t, history, 1)
	assert.Equal(t, "Boards of Canada - Dayvan Cowboy", history[0].Title)
}

func TestIdleExit_FiresWhenStoppedAndNoClients(t *testing.T) {
	s, _ := newTestServer(t, Config{IdleTimeout: 30 * time.Millisecond})

	s.mu.Lock()
	s.maybeArmIdleLocked()
	s.mu.Unlock()

	select {
	case <-s.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("idle exit did not fire")
	}
}

func TestIdleExit_HeldOffByConnectedClient(t *testing.T) {
	s, _ := newTestServer(t, Config{IdleTimeout: 30 * time.Millisecond})
	c := connect(t, s)
	c.hello()

	select {
	case <-s.Done():
		t.Fatal("server exited despite a connected client")
	case <-time.After(150 * time.Millisecond):
	}
}

func TestIdleExit_HeldOffByPlayback(t *testing.T) {
	s, _ := newTestServer(t, Config{IdleTimeout: 30 * time.Millisecond})
	c := connect(t, s)
	c.hello()
	decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "groovesalad"}))
	_ = c.nc.Close() // disconnect: playing keeps the server alive

	select {
	case <-s.Done():
		t.Fatal("server exited despite active playback")
	case <-time.After(150 * time.Millisecond):
	}
}

func TestShutdownRequest_StopsServer(t *testing.T) {
	s, player := newTestServer(t, Config{})
	c := connect(t, s)
	c.hello()
	decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "groovesalad"}))

	resp := c.call(protocol.MethodShutdown, nil)
	require.Empty(t, resp.Error)

	select {
	case <-s.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not complete")
	}
	player.mu.Lock()
	assert.False(t, player.playing)
	player.mu.Unlock()
}

func TestUnknownMethod(t *testing.T) {
	s, _ := newTestServer(t, Config{})
	c := connect(t, s)
	c.hello()

	resp := c.call("frobnicate", nil)

	assert.Contains(t, resp.Error, "unknown method")
}

func TestPlay_RefusedWhileShuttingDown(t *testing.T) {
	s, player := newTestServer(t, Config{})
	s.Shutdown()

	_, err := s.Play("groovesalad")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "shutting down")
	player.mu.Lock()
	assert.Empty(t, player.playURLs, "a play after shutdown must not reach the player")
	player.mu.Unlock()
}

func TestPlay_FailureAfterAStopIsSuperseded(t *testing.T) {
	s, _ := newTestServer(t, Config{})
	c := connect(t, s)
	c.hello()

	// The stop lands while the playlist fetch is still failing: the play's
	// answer is that it was overtaken, not its stale failure.
	resolveStreamURLs = func(string, string) ([]string, error) {
		s.Stop()
		return nil, errors.New("resolve failed")
	}
	resp := c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "groovesalad"})

	assert.Equal(t, protocol.ErrSuperseded.Error(), resp.Error)
	assert.Equal(t, protocol.StatusStopped, s.Snapshot().Status)
	assert.Empty(t, s.Snapshot().StreamError, "the stopped state carries no stale error")
}

func TestPlay_ErrorTextIsSanitized(t *testing.T) {
	s, _ := newTestServer(t, Config{})
	c := connect(t, s)
	c.hello()

	// Errors can quote network input, such as the host a stream redirected to.
	resolveStreamURLs = func(string, string) ([]string, error) {
		return nil, errors.New("redirect to disallowed host \u009b2Jevil")
	}
	resp := c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "groovesalad"})

	assert.Contains(t, resp.Error, "disallowed host 2Jevil")
	assert.NotContains(t, s.Snapshot().StreamError, "\u009b")
	assert.Contains(t, s.Snapshot().StreamError, "2Jevil")
}

func TestPlay_FailedSwitchStopsThePreviousSession(t *testing.T) {
	s, player := newTestServer(t, Config{})
	c := connect(t, s)
	c.hello()
	decodeState(t, c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "groovesalad"}))

	// Switching to a channel whose every candidate fails to resolve must
	// not leave the old channel's audio running under the new status.
	resolveStreamURLs = func(string, string) ([]string, error) { return nil, errors.New("resolve failed") }
	resp := c.call(protocol.MethodPlay, protocol.PlayParams{ChannelID: "dronezone"})
	assert.Contains(t, resp.Error, "resolve failed")
	assert.Equal(t, protocol.StatusReconnecting, s.Snapshot().Status)
	player.mu.Lock()
	assert.False(t, player.playing, "the previous session must be stopped")
	player.mu.Unlock()
}

// flakyListener fails Accept with err its first failures times (forever
// when failures is negative), then accepts from the wrapped listener.
type flakyListener struct {
	net.Listener
	err error

	mu       sync.Mutex
	failures int
	calls    int
}

func (l *flakyListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	l.calls++
	if l.failures != 0 {
		l.failures--
		l.mu.Unlock()
		return nil, l.err
	}
	l.mu.Unlock()
	return l.Listener.Accept()
}

func (l *flakyListener) acceptCalls() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.calls
}

// listenFlaky listens on loopback TCP behind a flakyListener that fails
// like a process out of file descriptors.
func listenFlaky(t *testing.T, failures int) *flakyListener {
	t.Helper()
	raw, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	emfile := &net.OpError{Op: "accept", Net: "tcp", Err: os.NewSyscallError("accept", syscall.EMFILE)}
	return &flakyListener{Listener: raw, err: emfile, failures: failures}
}

// TestAcceptLoop_SurvivesRunningOutOfDescriptors covers EMFILE, which Go
// hands back from Accept: it used to end the accept loop and with it the
// whole daemon, music included.
func TestRun_AfterShutdownReturnsAtOnce(t *testing.T) {
	s, _ := newTestServer(t, Config{})
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	// A signal handled before Run got going: Shutdown finds no listeners.
	s.Shutdown()
	runDone := make(chan error, 1)
	go func() { runDone <- s.Run(ln) }()

	select {
	case err := <-runDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Run blocked in Accept after Shutdown")
	}
	_, err = ln.Accept()
	assert.ErrorIs(t, err, net.ErrClosed, "the listener Run was handed is closed")
}

func TestAcceptLoop_SurvivesRunningOutOfDescriptors(t *testing.T) {
	logs := captureLog(t)
	s, _ := newTestServer(t, Config{})
	ln := listenFlaky(t, 3)
	loopDone := make(chan error, 1)
	go func() { loopDone <- s.acceptLoop(ln) }()
	require.Eventually(t, func() bool { return ln.acceptCalls() == 4 }, 2*time.Second, time.Millisecond,
		"the loop must go on accepting after three failures")

	c, err := client.DialEndpoint(client.Endpoint{Network: "tcp", Address: ln.Addr().String()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	hr, err := c.Hello("test")
	require.NoError(t, err, "the connection after the failures must be served")
	assert.Equal(t, "test", hr.ServerVersion)
	assert.Equal(t, 1, strings.Count(logs.String(), "too many open files"), "one log line per run of failures")

	s.Shutdown()
	require.NoError(t, ln.Close())
	select {
	case err := <-loopDone:
		assert.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("accept loop did not end with the shutdown")
	}
}

func TestAcceptLoop_ShutdownEndsTheBackoff(t *testing.T) {
	captureLog(t)
	s, _ := newTestServer(t, Config{})
	ln := listenFlaky(t, -1)
	loopDone := make(chan error, 1)
	go func() { loopDone <- s.acceptLoop(ln) }()
	require.Eventually(t, func() bool { return ln.acceptCalls() >= 3 }, 2*time.Second, time.Millisecond)

	s.Shutdown() // the listener itself stays open: only done ends the wait
	select {
	case err := <-loopDone:
		assert.NoError(t, err, "a loop ended by Shutdown reports no error")
	case <-time.After(acceptRetryMax / 2):
		t.Fatal("accept loop kept backing off after Shutdown")
	}
}

func TestAcceptLoop_ReturnsWhenTheListenerIsClosedUnderIt(t *testing.T) {
	s, _ := newTestServer(t, Config{})
	ln := listenFlaky(t, 0)
	loopDone := make(chan error, 1)
	go func() { loopDone <- s.acceptLoop(ln) }()

	require.NoError(t, ln.Close())
	select {
	case err := <-loopDone:
		assert.ErrorIs(t, err, net.ErrClosed)
	case <-time.After(5 * time.Second):
		t.Fatal("accept loop kept going on a closed listener")
	}
}

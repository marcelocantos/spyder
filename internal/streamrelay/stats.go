// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package streamrelay

import (
	"encoding/json"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/marcelocantos/spyder/internal/streamstats"
)

// Per-session bandwidth history (🎯T283): every second the relay records
// what it piped each way, so a session's Mbit/s can be given as a
// distribution, live and after it ends.

// DefaultSampleInterval is how often a session's counts are recorded.
const DefaultSampleInterval = time.Second

// maxSamples bounds one session's history (three hours of seconds). Older
// seconds are dropped from the distribution; the totals keep counting.
const maxSamples = 3 * 60 * 60

// maxEnded is how many ended sessions keep their summary.
const maxEnded = 64

// minFinalSample is the shortest tail interval recorded when a session
// ends between ticks; a shorter one would show as a spike or a dip.
const minFinalSample = 250 * time.Millisecond

// SessionStats is one session's bandwidth, live or ended.
type SessionStats struct {
	SessionID       string                   `json:"session_id"`
	Server          string                   `json:"server"`
	PlayerRemote    string                   `json:"player_remote"`
	PlayerPathClass PathClass                `json:"player_path_class"`
	Live            bool                     `json:"live"`
	StartedAt       time.Time                `json:"started_at"`
	EndedAt         *time.Time               `json:"ended_at,omitempty"`
	Relay           streamstats.RelaySummary `json:"relay"`
	Samples         []streamstats.Sample     `json:"samples,omitempty"`
}

// sampler is one session's per-interval history.
type sampler struct {
	mu        sync.Mutex
	started   time.Time // when piping began; zero until then
	last      time.Time
	lastTotal [4]uint64 // bytes s2p, frames s2p, bytes p2s, frames p2s
	samples   []streamstats.Sample
}

func (s *session) totals() [4]uint64 {
	return [4]uint64{s.s2p.bytes.Load(), s.s2p.frames.Load(), s.p2s.bytes.Load(), s.p2s.frames.Load()}
}

// record appends the counts since the previous sample.
func (s *session) record(now time.Time, final bool) {
	sm := &s.stats
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if sm.started.IsZero() {
		return
	}
	iv := now.Sub(sm.last)
	t := s.totals()
	d := [4]uint64{}
	for i := range t {
		d[i] = t[i] - sm.lastTotal[i]
	}
	if final && iv < minFinalSample && len(sm.samples) > 0 {
		// Too short to stand as its own interval: fold the tail into the
		// last one so nothing piped goes uncounted.
		l := &sm.samples[len(sm.samples)-1]
		l.At, l.Interval = now, l.Interval+iv
		l.BytesS2P += d[0]
		l.FramesS2P += d[1]
		l.BytesP2S += d[2]
		l.FramesP2S += d[3]
	} else {
		sm.samples = append(sm.samples, streamstats.Sample{
			At: now, Interval: iv,
			BytesS2P: d[0], FramesS2P: d[1], BytesP2S: d[2], FramesP2S: d[3],
		})
	}
	if len(sm.samples) > maxSamples {
		sm.samples = sm.samples[len(sm.samples)-maxSamples:]
	}
	sm.last, sm.lastTotal = now, t
}

// startSampling begins the session's history and records one sample per
// interval until done closes.
func (s *session) startSampling(interval time.Duration, done <-chan struct{}) {
	now := time.Now()
	s.stats.mu.Lock()
	s.stats.started, s.stats.last, s.stats.lastTotal = now, now, s.totals()
	s.stats.mu.Unlock()
	go func() {
		tk := time.NewTicker(interval)
		defer tk.Stop()
		for {
			select {
			case <-done:
				return
			case now := <-tk.C:
				s.record(now, false)
			}
		}
	}()
}

// snapshotStats summarises the session as it stands.
func (s *session) snapshotStats(withSamples bool) SessionStats {
	s.stats.mu.Lock()
	samples := append([]streamstats.Sample(nil), s.stats.samples...)
	started := s.stats.started
	s.stats.mu.Unlock()
	if started.IsZero() {
		started = s.started
	}
	st := SessionStats{
		SessionID:       s.id,
		Server:          s.server.name,
		PlayerRemote:    s.playerRemote,
		PlayerPathClass: ClassifyRemote(s.playerRemote),
		StartedAt:       started,
		Relay:           streamstats.SummarizeRelay(samples, s.s2p.maxSz.Load()),
	}
	// Totals come from the counters, which outlive the bounded history.
	t := s.totals()
	st.Relay.BytesS2P, st.Relay.FramesS2P, st.Relay.BytesP2S, st.Relay.FramesP2S = t[0], t[1], t[2], t[3]
	if withSamples {
		st.Samples = samples
	}
	return st
}

// endedStats keeps ended sessions' summaries, newest last.
type endedStats struct {
	mu   sync.Mutex
	list []endedSession
}

type endedSession struct {
	summary SessionStats
	samples []streamstats.Sample
}

func (e *endedStats) add(s *session, now time.Time) SessionStats {
	s.record(now, true)
	st := s.snapshotStats(true)
	samples := st.Samples
	st.Samples = nil
	st.EndedAt = &now
	s.stats.mu.Lock()
	piped := !s.stats.started.IsZero()
	s.stats.mu.Unlock()
	if !piped {
		// The server never opened the wire: nothing flowed to summarise.
		return st
	}
	e.mu.Lock()
	e.list = append(e.list, endedSession{summary: st, samples: samples})
	if len(e.list) > maxEnded {
		e.list = e.list[len(e.list)-maxEnded:]
	}
	e.mu.Unlock()
	return st
}

// Stats returns the bandwidth of live sessions and of recently ended ones,
// optionally only for one server: live sessions first, then ended ones,
// newest first. withSamples includes each session's per-second history.
func (r *Relay) Stats(server string, withSamples bool) []SessionStats {
	r.mu.Lock()
	live := make([]*session, 0, len(r.sessions))
	for _, s := range r.sessions {
		if server == "" || s.server.name == server {
			live = append(live, s)
		}
	}
	r.mu.Unlock()
	out := make([]SessionStats, 0, len(live))
	for _, s := range live {
		st := s.snapshotStats(withSamples)
		st.Live = true
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StartedAt.After(out[j].StartedAt) })

	r.ended.mu.Lock()
	defer r.ended.mu.Unlock()
	for i := len(r.ended.list) - 1; i >= 0; i-- {
		e := r.ended.list[i]
		if server != "" && e.summary.Server != server {
			continue
		}
		st := e.summary
		if withSamples {
			st.Samples = e.samples
		}
		out = append(out, st)
	}
	return out
}

// HandleStats handles GET /stream/stats[?server=NAME][&samples=1].
func (r *Relay) HandleStats(w http.ResponseWriter, req *http.Request) {
	q := req.URL.Query()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"sessions": r.Stats(q.Get("server"), q.Get("samples") == "1"),
	})
}

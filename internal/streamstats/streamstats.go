// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package streamstats answers "what bandwidth does this stream need?"
// (🎯T283). It summarises two sources:
//
//   - the relay's own per-second counts of the bytes and messages it piped
//     between a game server and a player (transport-opaque: one WebSocket
//     message is one frame), which every player gets; and
//   - the player's per-second "PlayerFPS: …" log line, which only the player
//     can write: frames presented and shed, arrivals, transit, and the
//     server's own frame rate and longest gap (ge 🎯T220).
package streamstats

import (
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// bitsPerByte converts byte rates to bit rates.
const bitsPerByte = 8

// bitsPerMegabit converts bit rates to Mbit/s.
const bitsPerMegabit = 1e6

// Sample is what the relay piped in one sampling interval.
type Sample struct {
	At        time.Time     `json:"at"`
	Interval  time.Duration `json:"-"`
	BytesS2P  uint64        `json:"bytes_s2p"`
	FramesS2P uint64        `json:"frames_s2p"`
	BytesP2S  uint64        `json:"bytes_p2s"`
	FramesP2S uint64        `json:"frames_p2s"`
}

// Dist is a distribution over the per-second values of one quantity.
type Dist struct {
	P10 float64 `json:"p10"`
	P50 float64 `json:"p50"`
	P90 float64 `json:"p90"`
	Max float64 `json:"max"`
	Avg float64 `json:"avg"`
}

// RelaySummary is the bandwidth a session used, from the relay's counts.
// Rates are per second of the session, so a second in which the server
// sent nothing counts as 0 Mbit/s.
type RelaySummary struct {
	Seconds   int    `json:"seconds"`
	BytesS2P  uint64 `json:"bytes_s2p"`
	FramesS2P uint64 `json:"frames_s2p"`
	BytesP2S  uint64 `json:"bytes_p2s"`
	FramesP2S uint64 `json:"frames_p2s"`
	MbpsS2P   Dist   `json:"mbps_s2p"`
	FPSSent   Dist   `json:"fps_sent"`
	MbpsP2S   Dist   `json:"mbps_p2s"`
	// BytesPerFrame is over the seconds that carried frames: each second
	// contributes its own mean frame size.
	BytesPerFrame Dist `json:"bytes_per_frame"`
	// MaxFrameBytes is the largest single message the server sent.
	MaxFrameBytes uint64 `json:"max_frame_bytes"`
}

// SummarizeRelay summarises per-interval samples. maxFrame is the largest
// single server message, which per-interval counts cannot recover.
func SummarizeRelay(samples []Sample, maxFrame uint64) RelaySummary {
	s := RelaySummary{Seconds: len(samples), MaxFrameBytes: maxFrame}
	var mbps, fps, up, bpf []float64
	for _, x := range samples {
		sec := x.Interval.Seconds()
		if sec <= 0 {
			sec = 1
		}
		s.BytesS2P += x.BytesS2P
		s.FramesS2P += x.FramesS2P
		s.BytesP2S += x.BytesP2S
		s.FramesP2S += x.FramesP2S
		mbps = append(mbps, float64(x.BytesS2P)*bitsPerByte/bitsPerMegabit/sec)
		fps = append(fps, float64(x.FramesS2P)/sec)
		up = append(up, float64(x.BytesP2S)*bitsPerByte/bitsPerMegabit/sec)
		if x.FramesS2P > 0 {
			bpf = append(bpf, float64(x.BytesS2P)/float64(x.FramesS2P))
		}
	}
	s.MbpsS2P = Distribution(mbps)
	s.FPSSent = Distribution(fps)
	s.MbpsP2S = Distribution(up)
	s.BytesPerFrame = Distribution(bpf)
	return s
}

// Distribution returns the nearest-rank percentiles, maximum and mean of
// vs, rounded to two decimal places. An empty vs gives zeros.
func Distribution(vs []float64) Dist {
	if len(vs) == 0 {
		return Dist{}
	}
	sorted := slices.Clone(vs)
	slices.Sort(sorted)
	var sum float64
	for _, v := range sorted {
		sum += v
	}
	return Dist{
		P10: round2(percentile(sorted, 10)),
		P50: round2(percentile(sorted, 50)),
		P90: round2(percentile(sorted, 90)),
		Max: round2(sorted[len(sorted)-1]),
		Avg: round2(sum / float64(len(sorted))),
	}
}

// percentile is the nearest-rank percentile of sorted values.
func percentile(sorted []float64, p float64) float64 {
	rank := int(math.Ceil(p / 100 * float64(len(sorted))))
	if rank < 1 {
		rank = 1
	}
	return sorted[rank-1]
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

// PlayerSecond is one PlayerFPS line: the player's view of one second.
type PlayerSecond struct {
	At time.Time
	// Presented is the frames per second the glass drew.
	Presented float64
	// Arrived and Mbps are what came off the wire.
	Arrived float64
	Mbps    float64
	// Server is the server's own frame rate (0 when the server does not
	// report it); ServerGapMaxMs its longest gap between frames, and
	// ServerBytes its mean bytes per frame.
	Server         float64
	HaveServer     bool
	ServerGapMaxMs float64
	ServerBytes    float64
	// TransitP50Ms and TransitP90Ms are arrival minus send time,
	// clock-corrected; HaveTransit is false when the player had no clock.
	TransitP50Ms float64
	TransitP90Ms float64
	HaveTransit  bool
	// Shed is packets applied without drawing because a newer one waited.
	Shed float64
	// Perf is the player's label for what limited the second.
	Perf string
	// PresentGapMaxMs is the glass's longest gap between presents.
	PresentGapMaxMs float64
	// Hitch is a present gap long enough to see. Stall is a hitch that
	// the server's longest frame gap explains, StallMs that gap (🎯T285).
	// StallLogged is true when the player logged stall= itself; older
	// players' lines are judged here by the same rule.
	Hitch       bool
	Stall       bool
	StallMs     float64
	StallLogged bool
}

// The stall rule, as in player/src/PerfMeter.cpp (kHitchBudgets,
// kStallMatchBudgets): a present gap of at least hitchBudgets frame
// budgets is a hitch, and the server's frame gap explains it when that gap
// is a hitch too and the present gap is no more than it plus
// stallMatchBudgets budgets. Lines do not carry the player's target rate,
// so the player's default is assumed.
const (
	hitchBudgets      = 3.0
	stallMatchBudgets = 2.0
	defaultTargetFPS  = 60.0
)

// judgeStall applies the stall rule to the logged gaps.
func judgeStall(presentGapMs float64, haveServer bool, serverGapMs float64) (hitch, stall bool) {
	budget := 1000 / defaultTargetFPS
	hitch = presentGapMs >= hitchBudgets*budget
	stall = hitch && haveServer && serverGapMs >= hitchBudgets*budget &&
		presentGapMs <= serverGapMs+stallMatchBudgets*budget
	return hitch, stall
}

var (
	playerFPSRe = regexp.MustCompile(`PlayerFPS: ([0-9.]+) fps over ([0-9.]+)s`)
	kvRe        = regexp.MustCompile(`(\w+)=("[^"]*"|\S+)`)
)

// ParsePlayerFPS parses one player log message. ok is false unless it is a
// PlayerFPS line with the perf suffix (older players log the frame rate
// only, which says nothing about bandwidth).
func ParsePlayerFPS(msg string) (PlayerSecond, bool) {
	m := playerFPSRe.FindStringSubmatch(msg)
	if m == nil {
		return PlayerSecond{}, false
	}
	var p PlayerSecond
	p.Presented, _ = strconv.ParseFloat(m[1], 64)
	kv := map[string]string{}
	for _, f := range kvRe.FindAllStringSubmatch(msg, -1) {
		kv[f[1]] = f[2]
	}
	if _, ok := kv["perf"]; !ok {
		return PlayerSecond{}, false
	}
	p.Perf = kv["perf"]
	p.Arrived = num(kv["arr"])
	p.Mbps = num(kv["mbps"])
	p.Shed = num(kv["shed"])
	if v, ok := kv["srv"]; ok && v != "n/a" {
		p.HaveServer = true
		p.Server = num(v)
		p.ServerGapMaxMs = num(kv["srv_gap_max"])
		p.ServerBytes = num(kv["srv_bytes"])
	}
	if v, ok := kv["transit_p50"]; ok {
		p.HaveTransit = true
		p.TransitP50Ms = num(v)
		p.TransitP90Ms = num(kv["transit_p90"])
	}
	if v, ok := kv["pint"]; ok { // "avg/maxms"
		if _, mx, found := strings.Cut(v, "/"); found {
			p.PresentGapMaxMs = num(mx)
		}
	}
	p.Hitch, p.Stall = judgeStall(p.PresentGapMaxMs, p.HaveServer, p.ServerGapMaxMs)
	if p.Stall {
		p.StallMs = p.ServerGapMaxMs
	}
	if v, ok := kv["stall"]; ok {
		p.Stall, p.StallMs, p.StallLogged = true, num(v), true
	}
	return p, true
}

// num parses a number with an optional unit suffix ("7.7ms", "35%").
func num(s string) float64 {
	s = strings.TrimRight(s, "ms%")
	v, _ := strconv.ParseFloat(s, 64)
	return v
}

// PlayerSummary is the player's view of a session.
type PlayerSummary struct {
	Seconds int `json:"seconds"`
	// Presented, Arrived and Shed are frames per second.
	Presented Dist `json:"presented_fps"`
	Arrived   Dist `json:"arrived_fps"`
	Shed      Dist `json:"shed_per_s"`
	Mbps      Dist `json:"mbps"`
	// Server* come from the seconds in which the server reported itself.
	ServerFPS      *Dist   `json:"server_fps,omitempty"`
	ServerBytes    *Dist   `json:"server_bytes_per_frame,omitempty"`
	ServerGapMaxMs float64 `json:"server_gap_max_ms,omitempty"`
	// TransitP50Ms is the distribution of each second's median transit,
	// TransitP90Ms of each second's 90th percentile.
	TransitP50Ms *Dist `json:"transit_p50_ms,omitempty"`
	TransitP90Ms *Dist `json:"transit_p90_ms,omitempty"`
	// Perf counts the seconds under each label.
	Perf map[string]int `json:"perf"`
	// HitchSeconds had a visible present gap; StallSeconds were hitches a
	// server stall explains, whatever their label, and StallMs is the
	// distribution of those stalls (🎯T285).
	HitchSeconds int   `json:"hitch_seconds"`
	StallSeconds int   `json:"stall_seconds"`
	StallMs      *Dist `json:"stall_ms,omitempty"`
}

// SummarizePlayer summarises the player's seconds.
func SummarizePlayer(secs []PlayerSecond) PlayerSummary {
	s := PlayerSummary{Seconds: len(secs), Perf: map[string]int{}}
	var pres, arr, shed, mbps, srv, srvBytes, t50, t90, stalls []float64
	for _, p := range secs {
		if p.Hitch {
			s.HitchSeconds++
		}
		if p.Stall {
			s.StallSeconds++
			stalls = append(stalls, p.StallMs)
		}
		pres = append(pres, p.Presented)
		arr = append(arr, p.Arrived)
		shed = append(shed, p.Shed)
		mbps = append(mbps, p.Mbps)
		s.Perf[p.Perf]++
		if p.HaveServer {
			srv = append(srv, p.Server)
			srvBytes = append(srvBytes, p.ServerBytes)
			s.ServerGapMaxMs = max(s.ServerGapMaxMs, p.ServerGapMaxMs)
		}
		if p.HaveTransit {
			t50 = append(t50, p.TransitP50Ms)
			t90 = append(t90, p.TransitP90Ms)
		}
	}
	s.Presented = Distribution(pres)
	s.Arrived = Distribution(arr)
	s.Shed = Distribution(shed)
	s.Mbps = Distribution(mbps)
	if len(srv) > 0 {
		d, b := Distribution(srv), Distribution(srvBytes)
		s.ServerFPS, s.ServerBytes = &d, &b
	}
	if len(t50) > 0 {
		a, b := Distribution(t50), Distribution(t90)
		s.TransitP50Ms, s.TransitP90Ms = &a, &b
	}
	if len(stalls) > 0 {
		d := Distribution(stalls)
		s.StallMs = &d
	}
	return s
}

// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package sever runs a device-side action that may cut the link it was
// sent over: turning off the Wi-Fi that adb runs on is the first.
//
// Such an action cannot be judged by its reply, because the reply travels
// over what it cuts. So the action runs on the device, detached, and three
// things are kept apart:
//
//   - whether it began. The launcher answers only after the detached
//     worker has written that it is armed, and the worker does nothing
//     until the launcher has written its go-ahead. A refusal therefore
//     proves that nothing was touched, an acknowledgement proves it began,
//     and a lost reply is neither: Uncertain.
//   - what happened. The worker keeps a journal on the device of what it
//     saw (never of what it asked for), and the journal is read back when
//     the device can be reached again.
//   - who undoes it. Before the worker acts it starts a watchdog, a second
//     detached process, which runs the restore step if the worker stops
//     before it has finished.
package sever

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Outcome is how far a severing action is known to have got.
type Outcome string

const (
	// Refused: the device was not touched, and that is known.
	Refused Outcome = "refused"
	// Uncertain: the launch was sent and no answer came back. The action
	// may be running.
	Uncertain Outcome = "uncertain"
	// Started: the worker acknowledged, and its end has not been read.
	Started Outcome = "started"
	// Completed: the journal shows the action and its restore both seen
	// to take effect.
	Completed Outcome = "completed"
	// Failed: the journal names a step that did not take effect.
	Failed Outcome = "failed"
)

// DeviceDir is where a journal is kept on an Android device.
const DeviceDir = "/data/local/tmp"

// Action is one severing action, as shell for the device's sh. Each field
// is the body of a function in the worker script, which has say (append a
// journal line), has (grep the journal) and now (the device's clock). The journal's own lines are
// "armed", "started", "done", "abandoned", "refused: ..." (both: nothing was
// touched), "failed: ..." and "watchdog: ...".
type Action struct {
	// Name keys the action's directory: one run of a name at a time.
	Name string
	// Guard runs in the launcher before anything else, after Helpers. To
	// refuse it prints "spyder-refused <reason>" and exits 0.
	Guard string
	// Helpers are shell functions the other bodies and Guard call.
	Helpers string
	// Prepare records what restore will need, before the watchdog starts.
	Prepare string
	// Act does the severing step and journals what it saw.
	Act string
	// Restore undoes it. The worker and the watchdog may both run it,
	// one after the other, so it reads the journal to skip what is done.
	Restore string
	// Limit is how many seconds the watchdog lets the worker run.
	Limit int
}

var safeName = regexp.MustCompile(`^[a-z0-9-]+$`)
var safeDir = regexp.MustCompile(`^/[A-Za-z0-9_./-]+$`)

const eof = "SPYDER_SEVER_EOF"

// Script is the launcher for one run. dir is the device directory the
// action's directory is made in (DeviceDir on a device); nonce marks the
// run and names its own directory, so no run reads or removes another's
// script or journal.
func (a Action) Script(dir, nonce string) (string, error) {
	if !safeName.MatchString(a.Name) || !safeName.MatchString(nonce) || !safeDir.MatchString(dir) || strings.Contains(dir, "..") {
		return "", fmt.Errorf("sever: unsafe name %q, nonce %q or directory %q", a.Name, nonce, dir)
	}
	for _, body := range []string{a.Helpers, a.Prepare, a.Act, a.Restore, a.Guard} {
		if strings.Contains(body, eof) {
			return "", fmt.Errorf("sever: %s: a body contains the script's end marker", a.Name)
		}
	}
	r := strings.NewReplacer("@PRELUDE@", prelude, "@ROOT@", root(dir, a.Name), "@NAME@", a.Name, "@NONCE@", nonce,
		"@GUARD@", a.Guard, "@HELPERS@", a.Helpers, "@PREPARE@", a.Prepare, "@ACT@", a.Act, "@RESTORE@", a.Restore,
		"@LIMIT@", strconv.Itoa(a.Limit), "@EOF@", eof)
	// Twice: the prelude carries marks of its own.
	return r.Replace(r.Replace(launcher)), nil
}

func root(dir, name string) string { return dir + "/spyder-sever-" + name }

// JournalCmd prints the journal of the run of name marked nonce, or nothing.
func JournalCmd(dir, name, nonce string) string {
	return "cat " + root(dir, name) + "/run-" + nonce + "/journal 2>/dev/null"
}

// The prelude opens both the launcher and the script it leaves behind. now
// prints the device's clock as seconds.milliseconds where its date gives
// fractions of a second, and as whole seconds where it does not.
const prelude = `n='@NONCE@'
root='@ROOT@'
d="$root/run-$n"
now() {
  t=$(date +%s%N 2>/dev/null)
  case "$t" in
  *[!0-9]*|'') date +%s ;;
  *) s=${t%?????????}; f=${t#"$s"}; echo "$s.${f%??????}" ;;
  esac
}
@HELPERS@
`

// The launcher answers on stdout: stderr and the exit status do not
// survive every way adb is run. It exits 0 for a refusal for the same
// reason: the refusal is its words, never a failure to be guessed at.
//
// One run of a name at a time, and the claim to be that run is made in one
// step that cannot half-happen. Each run has its own directory, run-NONCE,
// and its worker is running and written in pids there before the claim is
// made, so a claim always names a run whose processes can be looked for.
// The claim is a symbolic link, which is made with its text in one step and
// never over another: "claim" for the first run on a device, and after that
// "next" inside the directory of the run it follows, so two launchers that
// both find the last run over cannot both follow it. A run is over when
// none of its recorded processes is still a process of that run: the
// process's command line names the run's directory, so a number the device
// has given to another process since is not taken for it.
//
// Nothing here writes with ":": a redirection that fails on that command
// ends the shell, and a launcher that ends without a word cannot be told
// from one whose answer was lost.
//
// The run that holds the claim then points "claim" at itself and removes
// every other run's directory, each by one rename, so a launcher still
// reading an old one finds it whole or gone and never half-removed.
const launcher = `@PRELUDE@@GUARD@
# runs says whether process $2 is a process of run $1. Where it cannot be
# told what the process is, a process that is there counts as the run's: a
# launch is refused sooner than a run that may be going is taken over.
runs() {
  if [ -e /proc/self/cmdline ]; then
    [ -e "/proc/$2" ] || return 1
    [ -r "/proc/$2/cmdline" ] || return 0
    grep -q -a -- "run-$1/" "/proc/$2/cmdline"
    return
  fi
  if ps -o args= -p $$ >/dev/null 2>&1; then
    ps -ww -o args= -p "$2" 2>/dev/null | grep -q -- "run-$1/"
    return
  fi
  kill -0 "$2" 2>/dev/null
}
claim() {
  tries=0
  while [ $tries -lt 3 ]; do
    tries=$((tries+1))
    ln -s "$n" "$root/claim" 2>/dev/null && return 0
    c=$(readlink "$root/claim" 2>/dev/null) || continue
    x=$c
    hops=0
    while :; do
      case "$x" in *[!a-z0-9-]*|'') return 1 ;; esac
      y=$(readlink "$root/run-$x/next" 2>/dev/null) || break
      x=$y
      hops=$((hops+1))
      [ $hops -gt 100 ] && return 1
    done
    for p in $(cat "$root/run-$x/pids" 2>/dev/null); do
      runs "$x" "$p" && return 1
    done
    ln -s "$n" "$root/run-$x/next" 2>/dev/null && return 0
    [ -d "$root/run-$x" ] && return 1
    # The run the claim leads to has no directory. A run that takes the
    # claim moves it before it removes the last one's directory, so if the
    # claim has moved this is that, and the walk starts again. If it has
    # not, the directory was removed by something else, and it is put back
    # empty so that following it is still one step only one launcher wins.
    [ "$(readlink "$root/claim" 2>/dev/null)" = "$c" ] && [ "$x" = "$c" ] && mkdir "$root/run-$x" 2>/dev/null
  done
  return 1
}
mkdir -p "$root" 2>/dev/null
if ! mkdir "$d" 2>/dev/null; then
  echo "spyder-refused the journal directory $d could not be made on the device; nothing was touched"
  exit 0
fi
cat > "$d/run.sh" <<'@EOF@'
@PRELUDE@j="$d/journal"
say() { echo "$*" >> "$j"; }
has() { grep -q "$1" "$j" 2>/dev/null; }
prepare() {
@PREPARE@
}
act() {
@ACT@
}
restore() {
@RESTORE@
}
case "$1" in
worker)
  echo $$ >> "$d/pids"
  say "armed $n"
  i=0
  until [ -e "$d/go" ]; do
    i=$((i+1))
    if [ -e "$d/stop" ] || [ $i -gt 50 ]; then say abandoned; exit 0; fi
    sleep 0.1
  done
  prepare
  nohup setsid sh "$d/run.sh" watchdog $$ </dev/null >/dev/null 2>&1 &
  i=0
  until [ -e "$d/watch" ]; do
    i=$((i+1))
    if [ $i -gt 50 ]; then
      say 'refused: the watchdog that would undo this did not start; nothing was touched'
      exit 0
    fi
    sleep 0.1
  done
  # The launcher's answer leaves before the link can go.
  sleep 1
  say "started $(now)"
  act
  restore
  say done
  ;;
watchdog)
  echo $$ >> "$d/pids"
  echo watch > "$d/watch"
  i=0
  while kill -0 "$2" 2>/dev/null; do
    i=$((i+1))
    if [ $i -gt @LIMIT@ ]; then
      kill -9 "$2" 2>/dev/null
      say 'watchdog: the worker ran past its limit and was stopped'
      break
    fi
    sleep 1
  done
  has '^done$' && exit 0
  has '^started ' || exit 0
  say 'watchdog: the worker stopped before it had finished; restoring'
  restore
  say done
  ;;
esac
@EOF@
nohup setsid sh "$d/run.sh" worker </dev/null >/dev/null 2>&1 &
i=0
until grep -q "^armed $n\$" "$d/journal" 2>/dev/null; do
  i=$((i+1))
  if [ $i -gt 30 ]; then
    echo stop > "$d/stop"
    echo "spyder-refused the detached worker did not start on the device; nothing was touched"
    exit 0
  fi
  sleep 0.1
done
if ! claim; then
  echo stop > "$d/stop"
  echo "spyder-refused an earlier @NAME@ is still running on the device, or another is starting at this moment; nothing was touched"
  exit 0
fi
ln -s "$n" "$d/claim" 2>/dev/null && mv -f "$d/claim" "$root/claim" 2>/dev/null
for o in "$root"/run-*; do
  [ "$o" = "$d" ] || mv "$o" "$root/old-$n-${o##*/run-}" 2>/dev/null
done
rm -rf "$root"/old-*
echo go > "$d/go"
echo "spyder-ack $n $(now)"
`

// Launch is what the launcher's answer says.
type Launch struct {
	Outcome Outcome // Refused, Uncertain or Started
	// Reason is the device's refusal, or why the answer is uncertain.
	Reason string
	// DeviceTime is the device's clock when it acknowledged, in seconds.
	DeviceTime int64
}

// adbNeverSent are adb's own words for a device it could not open a
// command on. They come from the adb server before anything is sent.
var adbNeverSent = regexp.MustCompile(`device '[^']*' not found|device offline|device unauthorized|no devices/emulators found|device still authorizing`)

// ReadLaunch classifies the launcher's answer. notSent says the caller
// knows the command never left the Mac.
func ReadLaunch(stdout, nonce string, err error, notSent bool) Launch {
	for line := range strings.SplitSeq(stdout, "\n") {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, "spyder-ack "+nonce); ok {
			at, _, _ := parseStamp(strings.TrimSpace(rest))
			return Launch{Outcome: Started, DeviceTime: at / 1000}
		}
		if reason, ok := strings.CutPrefix(line, "spyder-refused "); ok {
			return Launch{Outcome: Refused, Reason: reason}
		}
	}
	switch {
	case err != nil && (notSent || adbNeverSent.MatchString(err.Error())):
		return Launch{Outcome: Refused, Reason: "the command was not sent to the device: " + firstLine(err.Error())}
	case err != nil:
		return Launch{Outcome: Uncertain, Reason: "the device's answer was lost (" + firstLine(err.Error()) + ")"}
	}
	return Launch{Outcome: Uncertain, Reason: "the device gave no answer"}
}

// Journal is a run's journal as read back.
type Journal struct {
	Lines []string
}

// ReadJournal parses JournalCmd's output. ok is false when it is not the
// journal of the run marked nonce.
func ReadJournal(out, nonce string) (Journal, bool) {
	var j Journal
	for line := range strings.SplitSeq(out, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			j.Lines = append(j.Lines, line)
		}
	}
	if len(j.Lines) == 0 || j.Lines[0] != "armed "+nonce {
		return Journal{}, false
	}
	return j, true
}

// Has reports whether a line is word or begins with word and a space or
// colon.
func (j Journal) Has(word string) bool {
	_, ok := j.find(word)
	return ok
}

func (j Journal) find(word string) (string, bool) {
	for _, l := range j.Lines {
		if l == word {
			return "", true
		}
		if rest, ok := strings.CutPrefix(l, word); ok && (rest[0] == ' ' || rest[0] == ':') {
			return strings.TrimSpace(strings.TrimPrefix(rest, ":")), true
		}
	}
	return "", false
}

// Text is what follows word on its line.
func (j Journal) Text(word string) string {
	s, _ := j.find(word)
	return s
}

// Stamp is the device clock, in milliseconds, of a line such as "on
// 1798608586.123" or "on 1798608586". exact is false for the second form,
// where the device gave whole seconds and ms is the start of that second.
// ok is false when there is no such line.
func (j Journal) Stamp(word string) (ms int64, exact, ok bool) {
	return parseStamp(j.Text(word))
}

func parseStamp(s string) (ms int64, exact, ok bool) {
	whole, frac, exact := strings.Cut(s, ".")
	sec, err := strconv.ParseInt(whole, 10, 64)
	if err != nil || sec <= 0 {
		return 0, false, false
	}
	if !exact {
		return sec * 1000, false, true
	}
	f, err := strconv.ParseInt(frac, 10, 64)
	if err != nil || len(frac) != 3 || f < 0 {
		return sec * 1000, false, true
	}
	return sec*1000 + f, true, true
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return s
}

// SPDX-License-Identifier: Apache-2.0

package screen

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// The sound of a desktop is sent as 20 ms frames of signed 16-bit
// little-endian PCM, 48 kHz, two channels interleaved. Every frame is
// one binary WebSocket message:
//
//	byte 0     kind: 1 = PCM follows, 0 = silence marker (no payload)
//	byte 1-3   zero
//	byte 4-7   sequence number of the frame, big endian
//	byte 8-    PCM, 3840 bytes (kind 1 only)
//
// The sequence number counts every captured frame, sent or not, so
// the distance between two numbers times 20 ms is the time between
// the frames. It starts again from zero when the capture restarts.
//
// Frames that hold only silence are not sent. After the last frame
// with sound, the silence that follows is still sent for half a
// second, so a short pause does not cut the stream; then one silence
// marker tells the listener to play out what it has. An idle desktop
// therefore sends nothing.
const (
	// AudioRate is the sample rate in Hz.
	AudioRate = 48000
	// AudioChannels is the number of interleaved channels.
	AudioChannels = 2
	// AudioFrameMs is the length of one frame.
	AudioFrameMs = 20

	audioFrameBytes  = AudioRate / 1000 * AudioFrameMs * AudioChannels * 2
	audioHeaderBytes = 8
	audioKindSilence = 0
	audioKindPCM     = 1

	// audioSilencePeak is the largest sample value still taken as
	// silence. A sound server writes exact zeros when nothing plays;
	// the margin covers dither.
	audioSilencePeak = 2
	// audioHangover is how many silent frames are still sent after
	// the last frame with sound.
	audioHangover = 500 / AudioFrameMs
	// audioQueue is how many frames may wait for one listener. A
	// listener that falls further behind loses frames.
	audioQueue = 500 / AudioFrameMs

	audioBackoffMin = 500 * time.Millisecond
	audioBackoffMax = 15 * time.Second
)

// DefaultAudioCommand records what the default output device plays.
// It reads the monitor of the default sink, never a microphone. parec
// talks to PulseAudio and to PipeWire's PulseAudio service alike.
func DefaultAudioCommand() []string {
	return []string{
		"parec", "--format=s16le", "--rate=48000", "--channels=2",
		"--latency-msec=20", "--client-name=bamboo screens", "-d", "@DEFAULT_MONITOR@",
	}
}

// AudioAvailable reports whether the program that command starts is
// installed. A nil command means DefaultAudioCommand.
func AudioAvailable(command []string) bool {
	if len(command) == 0 {
		command = DefaultAudioCommand()
	}
	_, err := exec.LookPath(command[0])
	return err == nil
}

// AudioConfig describes where a desktop's sound comes from.
type AudioConfig struct {
	// Command writes PCM in the format above to its standard output
	// until it is killed. Nil means DefaultAudioCommand.
	Command []string
	// Owner, when set, is the user and group the command runs as. The
	// sound server belongs to the desktop's user, while the agent
	// usually runs as root.
	Owner *[2]int
	// Open replaces Command with another source of PCM. It is called
	// each time capture starts; closing the reader ends the capture.
	Open func(ctx context.Context) (io.ReadCloser, error)
	// Logger receives capture events. Nil means slog.Default.
	Logger *slog.Logger

	// backoff is the first wait before a failed capture is started
	// again. Zero means audioBackoffMin.
	backoff time.Duration
}

// AudioSource captures a desktop's sound for any number of listeners.
// Capture runs only while there is at least one listener. Nothing is
// written to disk.
type AudioSource struct {
	cfg AudioConfig
	log *slog.Logger

	mu        sync.Mutex
	listeners map[*AudioListener]struct{}
	stop      context.CancelFunc // set while capture runs
	done      chan struct{}      // closed when the last capture ended
	closed    bool
	wg        sync.WaitGroup
}

// NewAudioSource returns a source that is not capturing yet.
func NewAudioSource(cfg AudioConfig) *AudioSource {
	s := &AudioSource{cfg: cfg, log: cfg.Logger, listeners: map[*AudioListener]struct{}{}}
	if s.log == nil {
		s.log = slog.Default()
	}
	if len(s.cfg.Command) == 0 {
		s.cfg.Command = DefaultAudioCommand()
	}
	if s.cfg.backoff <= 0 {
		s.cfg.backoff = audioBackoffMin
	}
	return s
}

// AudioListener receives the frames of one AudioSource.
type AudioListener struct {
	src     *AudioSource
	frames  chan []byte
	dropped atomic.Uint64
	once    sync.Once
}

// Frames delivers the messages to send, header included. The slices
// are shared with other listeners and must not be changed.
func (l *AudioListener) Frames() <-chan []byte { return l.frames }

// Dropped returns how many frames this listener lost by being slow.
func (l *AudioListener) Dropped() uint64 { return l.dropped.Load() }

// Close stops delivery. Capture stops with the last listener.
func (l *AudioListener) Close() {
	l.once.Do(func() { l.src.remove(l) })
}

// Listen adds a listener and starts capture when it is the first.
func (s *AudioSource) Listen() *AudioListener {
	l := &AudioListener{src: s, frames: make(chan []byte, audioQueue)}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return l
	}
	s.listeners[l] = struct{}{}
	if s.stop == nil {
		ctx, cancel := context.WithCancel(context.Background())
		prev, done := s.done, make(chan struct{})
		s.stop, s.done = cancel, done
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer close(done)
			if prev != nil {
				<-prev // one capture at a time
			}
			s.run(ctx)
		}()
	}
	return l
}

func (s *AudioSource) remove(l *AudioListener) {
	s.mu.Lock()
	delete(s.listeners, l)
	var stop context.CancelFunc
	if len(s.listeners) == 0 {
		stop, s.stop = s.stop, nil
	}
	s.mu.Unlock()
	if stop != nil {
		stop()
	}
}

// Listeners returns how many listeners there are.
func (s *AudioSource) Listeners() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.listeners)
}

// Close stops capture for good and waits for it to end.
func (s *AudioSource) Close() {
	s.mu.Lock()
	s.closed = true
	s.listeners = map[*AudioListener]struct{}{}
	stop := s.stop
	s.stop = nil
	s.mu.Unlock()
	if stop != nil {
		stop()
	}
	s.wg.Wait()
}

// send hands one message to every listener. A listener whose queue is
// full loses the message; the others are not held up.
func (s *AudioSource) send(msg []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for l := range s.listeners {
		select {
		case l.frames <- msg:
		default:
			l.dropped.Add(1)
		}
	}
}

// run captures until ctx ends, starting again after a failure with a
// growing wait.
func (s *AudioSource) run(ctx context.Context) {
	wait := s.cfg.backoff
	lastErr := ""
	for ctx.Err() == nil {
		started := time.Now()
		err := s.capture(ctx)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > 10*time.Second {
			wait = s.cfg.backoff
		}
		// The same failure is logged once, not on every attempt.
		if msg := fmt.Sprint(err); msg != lastErr {
			s.log.Warn("screen sound capture stopped; retrying", "err", msg)
			lastErr = msg
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		wait = min(wait*2, max(audioBackoffMax, s.cfg.backoff))
	}
}

// capture reads frames from one run of the command and passes on
// those that hold sound.
func (s *AudioSource) capture(ctx context.Context) error {
	open := s.cfg.Open
	if open == nil {
		open = s.openCommand
	}
	r, err := open(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()
	// A read that waits for sound must end when the listeners leave.
	unblock := context.AfterFunc(ctx, func() { _ = r.Close() })
	defer unblock()

	var seq uint32
	live := false // sound was sent and no silence marker since
	quiet := 0    // silent frames in a row
	for {
		msg := make([]byte, audioHeaderBytes+audioFrameBytes)
		if _, err := io.ReadFull(r, msg[audioHeaderBytes:]); err != nil {
			return fmt.Errorf("capture ended: %w", err)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		binary.BigEndian.PutUint32(msg[4:], seq)
		seq++
		if audioSilent(msg[audioHeaderBytes:]) {
			quiet++
		} else {
			quiet, live = 0, true
		}
		switch {
		case !live:
		case quiet > audioHangover:
			live = false
			msg[0] = audioKindSilence
			s.send(msg[:audioHeaderBytes])
		default:
			msg[0] = audioKindPCM
			s.send(msg)
		}
	}
}

// audioSilent reports whether no sample of pcm is louder than
// audioSilencePeak.
func audioSilent(pcm []byte) bool {
	for i := 0; i+1 < len(pcm); i += 2 {
		v := int16(binary.LittleEndian.Uint16(pcm[i:])) //nolint:gosec // G115: reinterpreting the bits is the point
		if v > audioSilencePeak || v < -audioSilencePeak {
			return false
		}
	}
	return true
}

// openCommand starts the capture command. Closing the returned reader
// kills it.
func (s *AudioSource) openCommand(ctx context.Context) (io.ReadCloser, error) {
	ctx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(ctx, s.cfg.Command[0], s.cfg.Command[1:]...) //nolint:gosec // the operator's capture command
	cmd.WaitDelay = 2 * time.Second
	stderr := &tailWriter{max: 400}
	cmd.Stderr = stderr
	setAudioUser(cmd, s.cfg.Owner)
	out, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, err
	}
	return &commandReader{out: out, cmd: cmd, cancel: cancel, stderr: stderr}, nil
}

type commandReader struct {
	out    io.ReadCloser
	cmd    *exec.Cmd
	cancel context.CancelFunc
	stderr *tailWriter
	once   sync.Once
}

func (c *commandReader) Read(p []byte) (int, error) {
	n, err := c.out.Read(p)
	if err != nil {
		// The command's own words say more than "EOF".
		c.Close() //nolint:errcheck,gosec // only reaps the command
		if msg := c.stderr.String(); msg != "" {
			err = errors.New(msg)
		}
	}
	return n, err
}

func (c *commandReader) Close() error {
	c.once.Do(func() {
		c.cancel()
		_ = c.cmd.Wait()
	})
	return nil
}

// tailWriter keeps the first max bytes written to it.
type tailWriter struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func (w *tailWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if room := w.max - len(w.buf); room > 0 {
		w.buf = append(w.buf, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

func (w *tailWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return strings.TrimSpace(string(w.buf))
}

package tunnel

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// session carries one TCP connection over one WebSocket.
//
// Goroutines, all ended by cancel (which closes both connections):
//   - run: WebSocket → target (the read loop; also handles control frames);
//   - targetToWS: target → WebSocket;
//   - control: pings and pongs, written without a deadline, so they wait
//     behind blocked data instead of failing;
//   - watch: liveness, token expiry.
//
// The first cause closes the session, once (finish or record): it sends its
// close frame, the peer answers, and the session ends at most closeWait later.
type session struct {
	g      *Gateway
	ws     *websocket.Conn
	target net.Conn
	user   string
	addr   string // target as requested, for the audit log
	exp    time.Time
	start  time.Time

	ctx    context.Context
	cancel context.CancelFunc

	once    sync.Once
	closing atomic.Bool // a close frame was sent: data is discarded from now on
	code    int
	reason  string

	up, down atomic.Int64 // bytes client → target, target → client
	alive    liveness
}

func newSession(g *Gateway, ws *websocket.Conn, target net.Conn, user, addr string, exp time.Time) *session {
	ctx, cancel := context.WithCancel(context.Background())
	return &session{g: g, ws: ws, target: target, user: user, addr: addr, exp: exp, start: time.Now(), ctx: ctx, cancel: cancel}
}

// liveness records the frames received. The peer is lost when nothing
// arrives for LostAfter while the session reads the tunnel; the time spent
// writing to the target doesn't count (flow control is not a failure).
type liveness struct {
	last   atomic.Int64 // UnixNano of the last frame received
	paused atomic.Bool  // writing to the target, not reading the tunnel
}

func (l *liveness) seen()   { l.last.Store(time.Now().UnixNano()) }
func (l *liveness) pause()  { l.paused.Store(true) }
func (l *liveness) resume() { l.seen(); l.paused.Store(false) }
func (l *liveness) lost(after time.Duration) bool {
	return !l.paused.Load() && time.Since(time.Unix(0, l.last.Load())) > after
}

// run serves the session until it ends, then writes the audit line.
func (s *session) run() {
	s.g.register(s)
	defer s.g.unregister(s)
	defer s.cancel()
	go func() { // unblocks every read and write once the session ends
		<-s.ctx.Done()
		s.ws.Close()
		s.target.Close()
	}()

	s.ws.SetReadLimit(MaxMessage) // a larger message: the library closes with 1009
	s.alive.seen()

	// The handlers run in the read loop and must not block: a ping is
	// answered by the control goroutine (only the latest needs an answer).
	pongs := make(chan string, 1)
	s.ws.SetPingHandler(func(data string) error {
		s.alive.seen()
		select {
		case <-pongs:
		default:
		}
		pongs <- data
		return nil
	})
	s.ws.SetPongHandler(func(string) error { s.alive.seen(); return nil })
	// The default close handler echoes a received close frame.

	go s.control(pongs)
	go s.watch()
	go s.targetToWS()
	s.wsToTarget()

	s.g.log.Info("tunnel closed",
		"user", s.user,
		"target", s.addr,
		"bytes_up", s.up.Load(),
		"bytes_down", s.down.Load(),
		"duration", time.Since(s.start).Round(time.Millisecond).String(),
		"close_code", s.code,
		"close_reason", s.reason,
	)
}

// record sets the session's end cause, if none was set yet, without sending
// anything (the peer closed, or is gone).
func (s *session) record(code int, reason string) {
	s.once.Do(func() { s.code, s.reason = code, reason })
}

// finish ends the session from this side: the first cause sends its close
// frame (after any data already queued) and the session ends when the peer
// answers, or closeWait later.
func (s *session) finish(code int, reason string) {
	s.once.Do(func() {
		s.code, s.reason = code, reason
		s.closing.Store(true)
		time.AfterFunc(closeWait, s.cancel)
		_ = s.ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason), time.Now().Add(closeWait))
	})
}

// wsToTarget is the read loop: each binary message is written to the target
// through a fixed buffer. It returns when the session ends.
func (s *session) wsToTarget() {
	buf := make([]byte, MaxMessage)
	for {
		typ, r, err := s.ws.NextReader() // reassembles fragmented messages
		if err != nil {
			s.endRead(err)
			return
		}
		s.alive.seen()
		if s.closing.Load() {
			// After our close frame, data travelling this way is discarded.
			if _, err := io.Copy(io.Discard, r); err != nil {
				s.endRead(err)
				return
			}
			continue
		}
		if typ != websocket.BinaryMessage {
			go s.finish(websocket.CloseUnsupportedData, "text message")
			continue
		}
		for {
			n, rerr := r.Read(buf) // never more than MaxMessage in all (read limit)
			if n > 0 {
				s.alive.pause()
				_, werr := s.target.Write(buf[:n])
				s.alive.resume()
				if werr != nil {
					go s.finish(CloseTargetFailed, "target connection failed")
					break
				}
				s.up.Add(int64(n))
			}
			if rerr == io.EOF {
				break // end of this message (an empty message adds nothing)
			}
			if rerr != nil {
				s.endRead(rerr)
				return
			}
		}
	}
}

// endRead records why the read loop ended.
func (s *session) endRead(err error) {
	var ce *websocket.CloseError
	switch {
	case errors.As(err, &ce):
		s.record(ce.Code, "client closed") // the default handler echoed it
	case errors.Is(err, websocket.ErrReadLimit):
		s.record(websocket.CloseMessageTooBig, "message too big") // the library sent the close
	default:
		s.record(websocket.CloseAbnormalClosure, "connection lost")
	}
}

// targetToWS copies the target's bytes to the client, one binary message per
// read of at most MaxMessage bytes. At the target's end it closes the session:
// 1000 at EOF (after the data read before it), 4002 on an error.
func (s *session) targetToWS() {
	buf := make([]byte, MaxMessage)
	for {
		n, err := s.target.Read(buf)
		if n > 0 && !s.closing.Load() {
			if werr := s.ws.WriteMessage(websocket.BinaryMessage, buf[:n]); werr != nil {
				if !errors.Is(werr, websocket.ErrCloseSent) {
					s.record(websocket.CloseAbnormalClosure, "connection lost")
					s.cancel()
				}
				return
			}
			s.down.Add(int64(n))
		}
		if err != nil {
			if s.ctx.Err() != nil {
				return // the session is ending for another reason
			}
			if errors.Is(err, io.EOF) {
				s.finish(websocket.CloseNormalClosure, "")
			} else {
				s.finish(CloseTargetFailed, "target connection failed")
			}
			return
		}
	}
}

// control writes the pings, every PingInterval, and the pongs. They are
// written without a deadline: behind data blocked by flow control they wait
// and go out late, and they never end the session for being late.
func (s *session) control(pongs <-chan string) {
	t := time.NewTicker(s.g.cfg.PingInterval)
	defer t.Stop()
	for {
		typ, data := websocket.PingMessage, ""
		select {
		case <-s.ctx.Done():
			return
		case data = <-pongs:
			typ = websocket.PongMessage
		case <-t.C:
		}
		if err := s.ws.WriteControl(typ, []byte(data), time.Time{}); err != nil {
			if !errors.Is(err, websocket.ErrCloseSent) {
				s.record(websocket.CloseAbnormalClosure, "connection lost")
				s.cancel()
			}
			return
		}
	}
}

// watch ends the session when the token expires (4001) or the client is
// lost: nothing received for LostAfter while reading the tunnel.
func (s *session) watch() {
	expiry := time.NewTimer(time.Until(s.exp))
	defer expiry.Stop()
	t := time.NewTicker(s.g.cfg.LostAfter / 4)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-expiry.C:
			s.finish(CloseTokenExpired, "token expired")
		case <-t.C:
			if s.alive.lost(s.g.cfg.LostAfter) {
				s.record(websocket.CloseAbnormalClosure, "connection lost")
				s.cancel()
				return
			}
		}
	}
}

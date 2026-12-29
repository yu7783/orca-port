package auth

import "time"

const (
	failWindow  = time.Minute
	failPerPeer = 10
	failGlobal  = 100
	maxPeers    = 1024
)

type counter struct {
	n     int
	until time.Time
}

func (c *counter) add(now time.Time) {
	if !now.Before(c.until) {
		*c = counter{0, now.Add(failWindow)}
	}
	c.n++
}

// limiter は失敗回数を数える。覚える送信元は maxPeers まで。呼び出し側でロックする。
type limiter struct {
	peers  map[string]counter
	global counter
}

func (l *limiter) blocked(peer string, now time.Time) bool {
	c := l.peers[peer]
	return c.n >= failPerPeer && now.Before(c.until)
}

func (l *limiter) globalBlocked(now time.Time) bool {
	return l.global.n >= failGlobal && now.Before(l.global.until)
}

func (l *limiter) fail(peer string, now time.Time) {
	l.global.add(now)
	if l.peers == nil {
		l.peers = map[string]counter{}
	}
	c, ok := l.peers[peer]
	if !ok && len(l.peers) >= maxPeers {
		oldest, at := "", time.Time{}
		for k, v := range l.peers {
			if !now.Before(v.until) {
				delete(l.peers, k)
			} else if oldest == "" || v.until.Before(at) {
				oldest, at = k, v.until
			}
		}
		if len(l.peers) >= maxPeers {
			delete(l.peers, oldest)
		}
	}
	c.add(now)
	l.peers[peer] = c
}

package gateway

import (
	"math"
	"sync"
	"time"
)

type userLimit struct {
	active int
	tokens float64
	last   time.Time
}

type limits struct {
	mu              sync.Mutex
	active          int
	global, perUser int
	rate, burst     float64
	users           map[string]*userLimit
}

// acquire 在同一把锁下检查两级并发与 Bash 令牌桶。请求未获准时不会占用令牌，
// 文件工具共享并发名额，但不消耗 Bash 令牌。
func (l *limits) acquire(user string, bash bool, now time.Time) (func(), int) {
	l.mu.Lock()
	defer l.mu.Unlock()

	state := l.users[user]
	if state == nil {
		state = &userLimit{tokens: l.burst, last: now}
		l.users[user] = state
	}
	if l.active >= l.global || state.active >= l.perUser {
		return nil, 1
	}
	if bash {
		if retry := l.consume(state, now); retry != 0 {
			return nil, retry
		}
	}
	l.active++
	state.active++
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.active--
		state.active--
	}, 0
}

func (l *limits) consume(state *userLimit, now time.Time) int {
	elapsed := now.Sub(state.last).Seconds()
	if elapsed > 0 {
		state.tokens = math.Min(l.burst, state.tokens+elapsed*l.rate/60)
		state.last = now
	}
	if state.tokens < 1 {
		return int(math.Ceil((1 - state.tokens) * 60 / l.rate))
	}
	state.tokens--
	return 0
}

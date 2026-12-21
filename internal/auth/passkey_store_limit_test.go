package auth

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestLoop7_04_PasskeyChallengeStoreBoundedAndConcurrentSafe(t *testing.T) {
	store := NewPasskeyChallengeStore(5 * time.Minute)

	// 1. 多用户高频签发：总条目严格受 DefaultMaxPasskeyChallenges 上限约束，淘汰最旧保留最新
	var firstToken, lastToken string
	totalIssued := DefaultMaxPasskeyChallenges + 300
	for i := 0; i < totalIssued; i++ {
		uid := int64(i + 1)
		ch := store.Issue("authenticate", uid, fmt.Sprintf("user-%d", uid), "app.example.test", "https://app.example.test")
		if i == 0 {
			firstToken = ch.Token
		}
		lastToken = ch.Token
	}
	if got := store.Len(); got > DefaultMaxPasskeyChallenges {
		t.Fatalf("PasskeyChallengeStore 超过容量上限: got=%d max=%d", got, DefaultMaxPasskeyChallenges)
	}
	if _, ok := store.Consume(firstToken, "authenticate"); ok {
		t.Fatal("超限淘汰后最早的挑战条目不应仍然有效")
	}
	if _, ok := store.Consume(lastToken, "authenticate"); !ok {
		t.Fatal("最新的挑战条目应可正常消费")
	}

	// 2. 单用户高频刷挑战：不会挤掉其他正常用户的活跃挑战，且单用户条目受单用户配额约束
	store2 := NewPasskeyChallengeStore(5 * time.Minute)
	victim := store2.Issue("authenticate", 999, "victim", "app.example.test", "https://app.example.test")
	var attackerLatest string
	for i := 0; i < 64; i++ {
		ch := store2.Issue("authenticate", 1001, "flooder", "app.example.test", "https://app.example.test")
		attackerLatest = ch.Token
	}
	if got := store2.Len(); got > defaultMaxPasskeyChallengesPerUser+1 {
		t.Fatalf("单用户配额未生效: len=%d maxPerUser=%d", got, defaultMaxPasskeyChallengesPerUser)
	}
	if _, ok := store2.Consume(victim.Token, "authenticate"); !ok {
		t.Fatal("其他正常用户的挑战不应被单用户刷接口挤占淘汰")
	}
	if _, ok := store2.Consume(attackerLatest, "authenticate"); !ok {
		t.Fatal("单用户最新挑战应可正常消费")
	}

	// 3. 并发 Issue / Consume 在 -race 下零竞态且容量始终有界
	store3 := NewPasskeyChallengeStore(5 * time.Minute)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				uid := int64(worker*1000 + i + 1)
				ch := store3.Issue("authenticate", uid, fmt.Sprintf("w%d-u%d", worker, i), "app.example.test", "https://app.example.test")
				if i%3 == 0 {
					store3.Consume(ch.Token, "authenticate")
				}
			}
		}(g)
	}
	wg.Wait()
	if got := store3.Len(); got > DefaultMaxPasskeyChallenges {
		t.Fatalf("并发签发后容量超出上限: got=%d max=%d", got, DefaultMaxPasskeyChallenges)
	}
}

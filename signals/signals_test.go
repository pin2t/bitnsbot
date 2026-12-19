package signals

import "sync"
import "testing"

// A signal wakes every subscriber to its name and no others.
func TestFireWakesEverySubscriber(t *testing.T) {
    Reset()
    var a, b = Subscribe(Block), Subscribe(Block)
    var other = Subscribe(AddrStat)
    Send(Block)
    for i, ch := range []<-chan struct{}{a, b} {
        select {
        case <-ch:
        default:
            t.Errorf("subscriber %d was not woken", i)
        }
    }
    select {
    case <-other:
        t.Error("a signal reached a subscriber of another name")
    default:
    }
}

// Signals sent while one is pending are folded into it, and sending never
// blocks.
func TestFireCoalescesAndNeverBlocks(t *testing.T) {
    Reset()
    var ch = Subscribe(Block)
    for i := 0; i < 100; i++ { Send(Block) }
    select {
    case <-ch:
    default:
        t.Fatal("nothing pending after 100 fires")
    }
    select {
    case <-ch:
        t.Error("a second signal was queued; one pending is the contract")
    default:
    }
}

func TestFireWithNobodyListening(t *testing.T) {
    Reset()
    Send(Block)
    Send("nobody has this one")
}

// Sending and subscribing are safe at once.
func TestConcurrentFireAndSubscribe(t *testing.T) {
    Reset()
    var wg sync.WaitGroup
    for i := 0; i < 50; i++ {
        wg.Add(2)
        go func() { defer wg.Done(); Subscribe(Block) }()
        go func() { defer wg.Done(); Send(Block) }()
    }
    wg.Wait()
}

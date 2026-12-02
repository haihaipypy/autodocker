package updater

import (
	"testing"
	"time"
)

// acquire 的语义：没人跑时第一个直接开工，后面的排队等前一个 release。
func TestAcquireQueuesInOrder(t *testing.T) {
	u := &Updater{queue: newWaitQueue()}

	// 第一个：直接开工（返回 nil）。
	if wait := u.acquire(); wait != nil {
		t.Fatalf("第一个 acquire 应直接开工，却返回了等待通道")
	}
	if !u.Busy() {
		t.Fatalf("第一个任务开工后 Busy 应为 true")
	}

	// 第二个：排队（返回等待通道）。
	second := u.acquire()
	if second == nil {
		t.Fatalf("第二个 acquire 应排队等待，却直接开工了")
	}
	// Busy 仍为 true：第一个还在跑，第二个只是排上了队。
	if !u.Busy() {
		t.Fatalf("第一个任务还在跑，Busy 应为 true")
	}

	// 释放第一个：第二个的等待通道应被唤醒。
	u.release()

	select {
	case <-second:
		// 好：被唤醒了
	case <-time.After(2 * time.Second):
		t.Fatalf("release 后第二个任务没有被唤醒")
	}
}

// 连续排队：三个任务按顺序被唤醒。
func TestAcquireQueueFIFO(t *testing.T) {
	u := &Updater{queue: newWaitQueue()}

	first := u.acquire()
	if first != nil {
		t.Fatalf("第一个应直接开工")
	}
	second := u.acquire()
	third := u.acquire()

	u.release() // 唤醒 second
	select {
	case <-second:
	case <-time.After(2 * time.Second):
		t.Fatalf("second 未被唤醒")
	}

	// second 拿到执行权后 release，third 才被唤醒。
	u.release()
	select {
	case <-third:
	case <-time.After(2 * time.Second):
		t.Fatalf("third 未被唤醒")
	}
}

// 等待中被取消（ctx 超时）不会阻塞后续任务。
func TestAcquireCancelledWaiterDoesNotBlockOthers(t *testing.T) {
	u := &Updater{queue: newWaitQueue()}

	first := u.acquire()
	if first != nil {
		t.Fatalf("第一个应直接开工")
	}
	second := u.acquire() // 会排队，随后被「取消」
	third := u.acquire()  // 排在 second 后面
	_ = second

	// 模拟 second 等待被取消：它把自己占的槽退掉。
	u.mu.Lock()
	u.running = false
	u.mu.Unlock()
	u.queue.dequeue() // second 的槽被弹出

	// release 第一个，third 应该仍能正常拿到执行权（不被已取消的 second 卡死）。
	u.release()
	select {
	case <-third:
	case <-time.After(2 * time.Second):
		t.Fatalf("third 未被唤醒")
	}
}

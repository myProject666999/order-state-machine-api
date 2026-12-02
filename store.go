package orderstatemachine

import (
	"errors"
	"sync"
)

// 存储层错误带语义，由 HTTP 层映射成状态码。
var (
	errNotFound      = errors.New("order not found")
	errAlreadyExists = errors.New("order already exists")
	errVersion       = errors.New("version mismatch")
	errAmount        = errors.New("payment amount does not match order amount")
)

// conflictError 表示版本一致但流转表不允许，附带当前可用命令（字母序）。
type conflictError struct {
	allowed []string
}

func (e *conflictError) Error() string { return "command not allowed in current state" }

// PaymentInput 是到账通知的入参。
type PaymentInput struct {
	Txn         string
	AmountCents int64
	PaidAt      int64
}

// PaymentResult 是到账通知的处理结果。
// Outcome 取值：accepted / duplicate / orphaned / revived。
type PaymentResult struct {
	Outcome string
	Order   *Order
	Reason  string // 仅 orphaned 时有值：customer_canceled/order_progressed/paid_late
}

// ExpireResult 是超时任务的处理结果。Outcome 取值：expired / noop / too_early。
type ExpireResult struct {
	Outcome string
	Order   *Order
}

// Store 是带全局互斥锁的内存存储。
// 关键设计：每个公开方法整体持锁，所有“读-判断-写”都是一个临界区，
// 因而天然线性化——并发请求的结果与某个串行执行顺序完全一致，
// 这正是并发验收所要求的可观察行为（详见 DESIGN.md）。
type Store struct {
	mu     sync.Mutex
	orders map[string]*Order
	now    func() int64
}

// NewStore 构造内存存储。now 返回当前 Unix 秒，全部时间判断都只通过它获得。
func NewStore(now func() int64) *Store {
	return &Store{
		orders: make(map[string]*Order),
		now:    now,
	}
}

// Create 对应 POST /orders：创建时间取 now()，初始版本 1。
func (s *Store) Create(id string, amountCents int64) (*Order, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.orders[id]; ok {
		return nil, errAlreadyExists
	}
	o := &Order{
		ID:           id,
		AmountCents:  amountCents,
		CreatedAt:    s.now(),
		State:        StateCreated,
		Version:      1,
		CancelReason: "",
		Orphans:      []OrphanPayment{},
		SeenTxns:     make(map[string]int64),
		History:      []HistoryEntry{},
	}
	s.orders[id] = o
	return o.snapshot(), nil
}

// Get 返回订单深拷贝；不存在返回 errNotFound。
func (s *Store) Get(id string) (*Order, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.orders[id]
	if !ok {
		return nil, errNotFound
	}
	return o.snapshot(), nil
}

// Command 对应 POST /orders/{id}/commands。
// 调用方（HTTP 层）保证已完成 If-Match 检查并在锁外把版本号传进来；
// 进入临界区后再次比对版本——这一步是并发安全的落点：
// 两个同版本命令只有第一个能匹配成功，第二个必然得到 errVersion。
// 版本比较先于流转检查。
func (s *Store) Command(id, command string, expectedVersion int) (*Order, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.orders[id]
	if !ok {
		return nil, errNotFound
	}
	if o.Version != expectedVersion {
		return nil, errVersion
	}
	target, ok := commandTable[o.State][command]
	if !ok {
		return nil, &conflictError{allowed: allowedCommands(o.State)}
	}
	from := o.State
	o.State = target
	if command == "cancel" {
		o.CancelReason = cancelReasonCustomer
	}
	o.Version++
	o.History = append(o.History, HistoryEntry{
		Version: o.Version,
		From:    from,
		To:      target,
		Command: command,
	})
	return o.snapshot(), nil
}

// Payment 对应 POST /orders/{id}/payments。网关不发 If-Match，
// 幂等与互斥都由这一个临界区保证（见 DESIGN.md）。
func (s *Store) Payment(id string, in PaymentInput) (*PaymentResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.orders[id]
	if !ok {
		return nil, errNotFound
	}

	// 1) 金额不符：什么都不记，直接 422。
	// 即使 txn 已经来过，只要这次金额不符也一样（金额判断先于幂等判断）。
	if in.AmountCents != o.AmountCents {
		return nil, errAmount
	}

	// 2) 同一 txn 再次到达：不论订单当前是什么状态，都返回 duplicate，
	// 状态、版本、ETag 一律不变。
	if _, seen := o.SeenTxns[in.Txn]; seen {
		return &PaymentResult{Outcome: "duplicate", Order: o.snapshot()}, nil
	}

	switch {
	case o.State == StateCreated:
		// 3) CREATED 一律接受，不比较 paid_at——
		// 哪怕超时任务下一秒就要运行，按时到达的确认以 paid_at 为准。
		from := o.State
		o.State = StatePaid
		o.Version++
		o.SeenTxns[in.Txn] = in.AmountCents
		o.History = append(o.History, HistoryEntry{
			Version: o.Version,
			From:    from,
			To:      StatePaid,
			Command: "pay",
		})
		return &PaymentResult{Outcome: "accepted", Order: o.snapshot()}, nil

	case o.State == StateCanceled:
		deadline := o.CreatedAt + timeoutSeconds
		if o.CancelReason == cancelReasonExpired && in.PaidAt < deadline {
			// 4a) 超时取消 + paid_at 严格早于截止点：客户其实按时付了款。
			// 订单复活回 PAID，取消原因清空，历史留痕，txn 记入幂等表。
			from := o.State
			o.State = StatePaid
			o.CancelReason = ""
			o.Version++
			o.SeenTxns[in.Txn] = in.AmountCents
			o.History = append(o.History, HistoryEntry{
				Version: o.Version,
				From:    from,
				To:      StatePaid,
				Command: "pay",
			})
			return &PaymentResult{Outcome: "revived", Order: o.snapshot()}, nil
		}
		// 4b) 超时取消但付晚了，或是客户主动取消：钱记为孤儿，状态版本不动。
		reason := reasonPaidLate
		if o.CancelReason == cancelReasonCustomer {
			reason = reasonCustomerCanceled
		}
		o.Orphans = append(o.Orphans, OrphanPayment{
			Txn:         in.Txn,
			AmountCents: in.AmountCents,
			PaidAt:      in.PaidAt,
			Reason:      reason,
		})
		o.SeenTxns[in.Txn] = in.AmountCents
		return &PaymentResult{
			Outcome: "orphaned",
			Order:   o.snapshot(),
			Reason:  reason,
		}, nil

	default:
		// 5) 订单已处于 PAID/SHIPPED/COMPLETED/REFUNDED，新 txn 到账：
		// 不能让订单乱跳，钱进孤儿列表（order_progressed），状态版本不动。
		o.Orphans = append(o.Orphans, OrphanPayment{
			Txn:         in.Txn,
			AmountCents: in.AmountCents,
			PaidAt:      in.PaidAt,
			Reason:      reasonOrderProgressed,
		})
		o.SeenTxns[in.Txn] = in.AmountCents
		return &PaymentResult{
			Outcome: "orphaned",
			Order:   o.snapshot(),
			Reason:  reasonOrderProgressed,
		}, nil
	}
}

// Expire 对应 POST /orders/{id}/expire，由定时任务调用，不带 If-Match。
func (s *Store) Expire(id string) (*ExpireResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.orders[id]
	if !ok {
		return nil, errNotFound
	}
	if o.State != StateCreated {
		// 已支付/已取消/任何非 CREATED 状态：noop，不改动任何东西。
		return &ExpireResult{Outcome: "noop", Order: o.snapshot()}, nil
	}
	if s.now() < o.CreatedAt+timeoutSeconds {
		// 时间未到：409。
		return &ExpireResult{Outcome: "too_early", Order: o.snapshot()}, nil
	}
	from := o.State
	o.State = StateCanceled
	o.CancelReason = cancelReasonExpired
	o.Version++
	o.History = append(o.History, HistoryEntry{
		Version: o.Version,
		From:    from,
		To:      StateCanceled,
		Command: "expire",
	})
	return &ExpireResult{Outcome: "expired", Order: o.snapshot()}, nil
}

// History 返回按版本排列的状态变化记录（副本）。
func (s *Store) History(id string) ([]HistoryEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.orders[id]
	if !ok {
		return nil, errNotFound
	}
	return append([]HistoryEntry(nil), o.History...), nil
}

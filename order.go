package orderstatemachine

import "sort"

// State 是订单生命周期中的一个状态。
type State string

const (
	StateCreated   State = "CREATED"
	StatePaid      State = "PAID"
	StateShipped   State = "SHIPPED"
	StateCompleted State = "COMPLETED"
	StateRefunded  State = "REFUNDED"
	StateCanceled  State = "CANCELED"
)

// timeoutSeconds 是创建后允许未支付存活的秒数：created_at + 1800 即超时截止点。
const timeoutSeconds int64 = 1800

// 取消原因与孤儿支付原因码，全部集中定义，避免魔法字符串散落。
const (
	cancelReasonCustomer = "customer"
	cancelReasonExpired  = "expired"

	reasonCustomerCanceled = "customer_canceled"
	reasonOrderProgressed  = "order_progressed"
	reasonPaidLate         = "paid_late"
)

// OrphanPayment 是无法落到订单状态上、但必须留痕的到账。
// 钱不能凭空消失：每一笔孤儿支付都永久挂在订单上。
type OrphanPayment struct {
	Txn         string `json:"txn"`
	AmountCents int64  `json:"amount_cents"`
	PaidAt      int64  `json:"paid_at"`
	Reason      string `json:"reason"`
}

// HistoryEntry 记录一次状态变化。Version 是变化之后的版本号，
// Command 取触发者：用户命令沿用命令名，超时取消为 expire，到账为 pay。
type HistoryEntry struct {
	Version int    `json:"version"`
	From    State  `json:"from"`
	To      State  `json:"to"`
	Command string `json:"command"`
}

// Order 是内存中的订单聚合根。SeenTxns 是已处理过的 txn 幂等表，
// 记录该 txn 当时的金额，供重复通知与金额不符判断使用。
type Order struct {
	ID           string
	AmountCents  int64
	CreatedAt    int64
	State        State
	Version      int
	CancelReason string
	Orphans      []OrphanPayment
	SeenTxns     map[string]int64
	History      []HistoryEntry
}

// snapshot 在锁内返回深拷贝，处理器在锁外读取它，杜绝数据竞争。
func (o *Order) snapshot() *Order {
	cp := *o
	cp.Orphans = append([]OrphanPayment(nil), o.Orphans...)
	cp.History = append([]HistoryEntry(nil), o.History...)
	// SeenTxns 只在存储层内部使用，不对外暴露。
	cp.SeenTxns = nil
	return &cp
}

// commandTable 是唯一的流转表：状态 -> (命令 -> 目标状态)。
// 切片内的命令按字母序维护，409 响应直接输出即可。
var commandTable = map[State]map[string]State{
	StateCreated: {
		"cancel": StateCanceled,
	},
	StatePaid: {
		"refund": StateRefunded,
		"ship":   StateShipped,
	},
	StateShipped: {
		"complete": StateCompleted,
	},
}

// allowedCommands 返回当前状态下允许的命令，字母序；终态返回空切片而非 nil。
func allowedCommands(st State) []string {
	allowed := make([]string, 0, len(commandTable[st]))
	for cmd := range commandTable[st] {
		allowed = append(allowed, cmd)
	}
	sort.Strings(allowed)
	return allowed
}

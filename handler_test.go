package orderstatemachine

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
)

// ---- 测试夹具 ----

type fakeClock struct {
	t atomic.Int64
}

func (c *fakeClock) now() int64  { return c.t.Load() }
func (c *fakeClock) set(v int64) { c.t.Store(v) }

func newHandler(t *testing.T, start int64) (*fakeClock, http.Handler) {
	t.Helper()
	clock := &fakeClock{}
	clock.set(start)
	return clock, NewHandler(clock.now)
}

func doRequest(t *testing.T, h http.Handler, method, path string, body any, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode response %q: %v", rec.Body.String(), err)
	}
	return v
}

func createOrder(t *testing.T, h http.Handler, id string, amount int64) orderResponse {
	t.Helper()
	rec := doRequest(t, h, "POST", "/orders", createOrderRequest{ID: id, AmountCents: amount}, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: status = %d, want 201, body=%s", rec.Code, rec.Body.String())
	}
	return decode[orderResponse](t, rec)
}

func getOrder(t *testing.T, h http.Handler, id string) orderResponse {
	t.Helper()
	rec := doRequest(t, h, "GET", "/orders/"+id, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get: status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	return decode[orderResponse](t, rec)
}

func runCmd(t *testing.T, h http.Handler, id, command string, ifMatch string) *httptest.ResponseRecorder {
	t.Helper()
	headers := map[string]string{}
	if ifMatch != "" {
		headers["If-Match"] = ifMatch
	}
	return doRequest(t, h, "POST", "/orders/"+id+"/commands", commandRequest{Command: command}, headers)
}

func pay(t *testing.T, h http.Handler, id, txn string, amount, paidAt int64) *httptest.ResponseRecorder {
	t.Helper()
	return doRequest(t, h, "POST", "/orders/"+id+"/payments", paymentRequest{
		Txn: txn, AmountCents: amount, PaidAt: paidAt,
	}, nil)
}

func expire(t *testing.T, h http.Handler, id string) *httptest.ResponseRecorder {
	t.Helper()
	return doRequest(t, h, "POST", "/orders/"+id+"/expire", nil, nil)
}

// ---- 基础接口 ----

func TestCreateAndGetOrder(t *testing.T) {
	_, h := newHandler(t, 1000)

	rec := doRequest(t, h, "POST", "/orders", createOrderRequest{ID: "o1", AmountCents: 5000}, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want 201", rec.Code)
	}
	if got := rec.Header().Get("ETag"); got != `"1"` {
		t.Fatalf("create ETag = %q, want %q", got, `"1"`)
	}
	created := decode[orderResponse](t, rec)
	if created.State != StateCreated || created.Version != 1 || created.CancelReason != "" {
		t.Fatalf("unexpected created order: %+v", created)
	}
	if len(created.OrphanedPayments) != 0 {
		t.Fatalf("orphans = %v, want empty list", created.OrphanedPayments)
	}

	// 编号已存在 -> 409
	recDup := doRequest(t, h, "POST", "/orders", createOrderRequest{ID: "o1", AmountCents: 5000}, nil)
	if recDup.Code != http.StatusConflict {
		t.Fatalf("duplicate create status = %d, want 409", recDup.Code)
	}

	// GET 带同样的 ETag
	recGet := doRequest(t, h, "GET", "/orders/o1", nil, nil)
	if recGet.Code != http.StatusOK || recGet.Header().Get("ETag") != `"1"` {
		t.Fatalf("get status=%d etag=%q", recGet.Code, recGet.Header().Get("ETag"))
	}
	got := decode[orderResponse](t, recGet)
	if got.ID != "o1" || got.AmountCents != 5000 {
		t.Fatalf("get payload = %+v", got)
	}
}

// ---- 验收主流程：创建时间 1000，截止点 2800 ----

func TestExpireBoundaryAndRevival(t *testing.T) {
	clock, h := newHandler(t, 1000)
	createOrder(t, h, "o1", 5000)

	// 时间 2799 的 expire 返回 409，订单仍为 CREATED、版本 1
	clock.set(2799)
	if rec := expire(t, h, "o1"); rec.Code != http.StatusConflict {
		t.Fatalf("expire@2799 status = %d, want 409", rec.Code)
	}
	if got := getOrder(t, h, "o1"); got.State != StateCreated || got.Version != 1 {
		t.Fatalf("order after early expire: %+v", got)
	}

	// 时间 2800 的 expire 成功：CANCELED、版本 2、原因 expired、ETag "2"
	clock.set(2800)
	recExp := expire(t, h, "o1")
	if recExp.Code != http.StatusOK || recExp.Header().Get("ETag") != `"2"` {
		t.Fatalf("expire@2800 status=%d etag=%q", recExp.Code, recExp.Header().Get("ETag"))
	}
	expResp := decode[expireResponse](t, recExp)
	if expResp.Result != "expired" || expResp.Order.State != StateCanceled ||
		expResp.Order.Version != 2 || expResp.Order.CancelReason != "expired" {
		t.Fatalf("unexpected expire response: %+v", expResp)
	}

	// 2805 到达、paid_at=2799（严格早于截止点）-> revived，回 PAID、版本 3、原因清空
	clock.set(2805)
	recPay := pay(t, h, "o1", "txn-1", 5000, 2799)
	if recPay.Code != http.StatusOK || recPay.Header().Get("ETag") != `"3"` {
		t.Fatalf("revive pay status=%d etag=%q", recPay.Code, recPay.Header().Get("ETag"))
	}
	payResp := decode[paymentResponse](t, recPay)
	if payResp.Result != "revived" || payResp.Order.State != StatePaid ||
		payResp.Order.Version != 3 || payResp.Order.CancelReason != "" {
		t.Fatalf("unexpected revive response: %+v", payResp)
	}
	if len(payResp.Order.OrphanedPayments) != 0 {
		t.Fatalf("revived order should have no orphans: %+v", payResp.Order.OrphanedPayments)
	}

	// 复活后与普通已支付订单无异：可以 ship；再 expire 只能 noop
	if rec := runCmd(t, h, "o1", "ship", `"3"`); rec.Code != http.StatusOK {
		t.Fatalf("ship after revive status = %d, body=%s", rec.Code, rec.Body.String())
	}
	clock.set(3000)
	recNoop := expire(t, h, "o1")
	if recNoop.Code != http.StatusOK {
		t.Fatalf("expire after revive status = %d, want 200", recNoop.Code)
	}
	if decode[expireResponse](t, recNoop).Result != "noop" {
		t.Fatalf("expire after revive should be noop: %s", recNoop.Body.String())
	}

	// 历史：创建不算变化；expire(v2) 与 pay(v3) 两条，按版本排列
	recHist := doRequest(t, h, "GET", "/orders/o1/history", nil, nil)
	hist := decode[historyResponse](t, recHist)
	if len(hist.History) != 3 {
		t.Fatalf("history len = %d, want 3 (expire, pay, ship): %+v", len(hist.History), hist.History)
	}
	want := []HistoryEntry{
		{Version: 2, From: StateCreated, To: StateCanceled, Command: "expire"},
		{Version: 3, From: StateCanceled, To: StatePaid, Command: "pay"},
		{Version: 4, From: StatePaid, To: StateShipped, Command: "ship"},
	}
	for i, w := range want {
		if hist.History[i] != w {
			t.Fatalf("history[%d] = %+v, want %+v", i, hist.History[i], w)
		}
	}
}

func TestPaidAtDeadlineIsNotOnTime(t *testing.T) {
	clock, h := newHandler(t, 1000)
	createOrder(t, h, "o1", 5000)

	clock.set(2800)
	if rec := expire(t, h, "o1"); rec.Code != http.StatusOK {
		t.Fatalf("expire status = %d", rec.Code)
	}

	// paid_at == 2800（等于截止点，不算严格早于）-> 孤儿 paid_late，订单不动、版本 2
	clock.set(2805)
	rec := pay(t, h, "o1", "txn-late", 5000, 2800)
	if rec.Code != http.StatusOK {
		t.Fatalf("late pay status = %d", rec.Code)
	}
	resp := decode[paymentResponse](t, rec)
	if resp.Result != "orphaned" || resp.Reason != "paid_late" {
		t.Fatalf("late pay response = %+v", resp)
	}
	if rec.Header().Get("ETag") != `"2"` {
		t.Fatalf("ETag changed after orphan: %q", rec.Header().Get("ETag"))
	}
	got := getOrder(t, h, "o1")
	if got.State != StateCanceled || got.Version != 2 || got.CancelReason != "expired" {
		t.Fatalf("order changed after orphan: %+v", got)
	}
	if len(got.OrphanedPayments) != 1 {
		t.Fatalf("orphans = %+v", got.OrphanedPayments)
	}
	op := got.OrphanedPayments[0]
	if op.Txn != "txn-late" || op.AmountCents != 5000 || op.PaidAt != 2800 || op.Reason != "paid_late" {
		t.Fatalf("orphan entry = %+v", op)
	}
}

func TestCustomerCancelThenPaymentIsOrphan(t *testing.T) {
	_, h := newHandler(t, 1000)
	createOrder(t, h, "o1", 5000)

	// 客户在版本 1 上主动取消 -> CANCELED、版本 2、原因 customer
	rec := runCmd(t, h, "o1", "cancel", `"1"`)
	if rec.Code != http.StatusOK || rec.Header().Get("ETag") != `"2"` {
		t.Fatalf("cancel status=%d etag=%q", rec.Code, rec.Header().Get("ETag"))
	}
	canceled := decode[commandResponse](t, rec)
	if canceled.Order.State != StateCanceled || canceled.Order.CancelReason != "customer" {
		t.Fatalf("cancel response = %+v", canceled)
	}

	// paid_at=1500 的到账仍是孤儿（customer_canceled），版本停在 2
	recPay := pay(t, h, "o1", "txn-c", 5000, 1500)
	if recPay.Code != http.StatusOK {
		t.Fatalf("pay status = %d", recPay.Code)
	}
	payResp := decode[paymentResponse](t, recPay)
	if payResp.Result != "orphaned" || payResp.Reason != "customer_canceled" {
		t.Fatalf("pay after customer cancel = %+v", payResp)
	}
	got := getOrder(t, h, "o1")
	if got.State != StateCanceled || got.Version != 2 || len(got.OrphanedPayments) != 1 {
		t.Fatalf("order after orphan pay: %+v", got)
	}
	if got.OrphanedPayments[0].Reason != "customer_canceled" {
		t.Fatalf("orphan reason = %q", got.OrphanedPayments[0].Reason)
	}
}

func TestPaymentOnCreatedBeforeExpireRuns(t *testing.T) {
	clock, h := newHandler(t, 1000)
	createOrder(t, h, "o1", 5000)

	// 时间 2900 仍是 CREATED（expire 尚未运行），paid_at=2850 直接转 PAID、版本 2
	clock.set(2900)
	rec := pay(t, h, "o1", "txn-early", 5000, 2850)
	if rec.Code != http.StatusOK || rec.Header().Get("ETag") != `"2"` {
		t.Fatalf("pay status=%d etag=%q", rec.Code, rec.Header().Get("ETag"))
	}
	if r := decode[paymentResponse](t, rec); r.Result != "accepted" || r.Order.State != StatePaid {
		t.Fatalf("pay response = %+v", r)
	}

	// 随后的 expire 返回 noop
	recExp := expire(t, h, "o1")
	if recExp.Code != http.StatusOK {
		t.Fatalf("expire status = %d", recExp.Code)
	}
	if r := decode[expireResponse](t, recExp); r.Result != "noop" {
		t.Fatalf("expire response = %+v", r)
	}
	if got := getOrder(t, h, "o1"); got.State != StatePaid || got.Version != 2 {
		t.Fatalf("order after noop expire: %+v", got)
	}
}

// ---- 命令接口的版本与流转规则 ----

func TestCommandPreconditionsAndTransitionTable(t *testing.T) {
	_, h := newHandler(t, 1000)
	createOrder(t, h, "o1", 5000)

	// 缺 If-Match -> 428
	if rec := runCmd(t, h, "o1", "cancel", ""); rec.Code != http.StatusPreconditionRequired {
		t.Fatalf("missing If-Match status = %d, want 428", rec.Code)
	}
	// If-Match 无法解析 -> 412
	if rec := runCmd(t, h, "o1", "cancel", "abc"); rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("garbage If-Match status = %d, want 412", rec.Code)
	}
	// 未知命令 -> 422
	if rec := runCmd(t, h, "o1", "explode", `"1"`); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unknown command status = %d, want 422", rec.Code)
	}
	// 版本不一致 -> 412（即使该命令在当前状态也不合法，版本比较仍然优先）
	if rec := runCmd(t, h, "o1", "ship", `"99"`); rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("stale + invalid command status = %d, want 412", rec.Code)
	}
	// 版本一致但流转不允许 -> 409，CREATED 只允许 cancel
	recBad := runCmd(t, h, "o1", "ship", `"1"`)
	if recBad.Code != http.StatusConflict {
		t.Fatalf("invalid transition status = %d, want 409", recBad.Code)
	}
	bad := decode[conflictResponse](t, recBad)
	if len(bad.AllowedCommands) != 1 || bad.AllowedCommands[0] != "cancel" {
		t.Fatalf("allowed on CREATED = %v, want [cancel]", bad.AllowedCommands)
	}

	// 正常 cancel 成功，带新 ETag
	recOK := runCmd(t, h, "o1", "cancel", `"1"`)
	if recOK.Code != http.StatusOK || recOK.Header().Get("ETag") != `"2"` {
		t.Fatalf("cancel status=%d etag=%q", recOK.Code, recOK.Header().Get("ETag"))
	}
	// 终态 CANCELED 没有可用命令，列表为空
	recTerminal := runCmd(t, h, "o1", "cancel", `"2"`)
	if recTerminal.Code != http.StatusConflict {
		t.Fatalf("command on terminal status = %d, want 409", recTerminal.Code)
	}
	terminal := decode[conflictResponse](t, recTerminal)
	if len(terminal.AllowedCommands) != 0 {
		t.Fatalf("terminal allowed = %v, want []", terminal.AllowedCommands)
	}
}

// 规格最后一条验收：贴着版本走。
// 经过取消又复活的订单版本是 3：If-Match=2 的 cancel 必须 412（返回 409 算错）；
// If-Match=3 的 cancel 才是 409，且按字母序列出 refund 与 ship。
func TestVersionStickyCancelOnRevivedOrder(t *testing.T) {
	clock, h := newHandler(t, 1000)
	createOrder(t, h, "o1", 5000)
	clock.set(2800)
	if rec := expire(t, h, "o1"); rec.Code != http.StatusOK {
		t.Fatalf("expire: %s", rec.Body.String())
	}
	clock.set(2805)
	if rec := pay(t, h, "o1", "txn-1", 5000, 2799); rec.Code != http.StatusOK {
		t.Fatalf("revive: %s", rec.Body.String())
	}
	if got := getOrder(t, h, "o1"); got.Version != 3 || got.State != StatePaid {
		t.Fatalf("precondition: order = %+v", got)
	}

	recStale := runCmd(t, h, "o1", "cancel", `"2"`)
	if recStale.Code != http.StatusPreconditionFailed {
		t.Fatalf("If-Match=2 cancel status = %d, want 412 (409 would be wrong)", recStale.Code)
	}

	recCurrent := runCmd(t, h, "o1", "cancel", `"3"`)
	if recCurrent.Code != http.StatusConflict {
		t.Fatalf("If-Match=3 cancel status = %d, want 409", recCurrent.Code)
	}
	conflict := decode[conflictResponse](t, recCurrent)
	wantAllowed := []string{"refund", "ship"}
	if len(conflict.AllowedCommands) != 2 ||
		conflict.AllowedCommands[0] != wantAllowed[0] ||
		conflict.AllowedCommands[1] != wantAllowed[1] {
		t.Fatalf("allowed on PAID = %v, want %v", conflict.AllowedCommands, wantAllowed)
	}
}

func TestFullHappyPaths(t *testing.T) {
	t.Run("ship then complete", func(t *testing.T) {
		_, h := newHandler(t, 1000)
		createOrder(t, h, "o1", 5000)
		if rec := pay(t, h, "o1", "t1", 5000, 1100); rec.Code != http.StatusOK {
			t.Fatalf("pay: %s", rec.Body.String())
		}
		if rec := runCmd(t, h, "o1", "ship", `"2"`); rec.Code != http.StatusOK {
			t.Fatalf("ship: %s", rec.Body.String())
		}
		rec := runCmd(t, h, "o1", "complete", `"3"`)
		if rec.Code != http.StatusOK || rec.Header().Get("ETag") != `"4"` {
			t.Fatalf("complete status=%d etag=%q", rec.Code, rec.Header().Get("ETag"))
		}
		got := getOrder(t, h, "o1")
		if got.State != StateCompleted || got.Version != 4 {
			t.Fatalf("final = %+v", got)
		}
		// COMPLETED 是终态
		recTerm := runCmd(t, h, "o1", "ship", `"4"`)
		if recTerm.Code != http.StatusConflict {
			t.Fatalf("command on COMPLETED status = %d, want 409", recTerm.Code)
		}
		if len(decode[conflictResponse](t, recTerm).AllowedCommands) != 0 {
			t.Fatalf("COMPLETED should allow no commands")
		}
	})

	t.Run("refund", func(t *testing.T) {
		_, h := newHandler(t, 1000)
		createOrder(t, h, "o2", 5000)
		if rec := pay(t, h, "o2", "t1", 5000, 1100); rec.Code != http.StatusOK {
			t.Fatalf("pay: %s", rec.Body.String())
		}
		rec := runCmd(t, h, "o2", "refund", `"2"`)
		if rec.Code != http.StatusOK || rec.Header().Get("ETag") != `"3"` {
			t.Fatalf("refund status=%d etag=%q", rec.Code, rec.Header().Get("ETag"))
		}
		if got := getOrder(t, h, "o2"); got.State != StateRefunded {
			t.Fatalf("state = %s, want REFUNDED", got.State)
		}
	})
}

// ---- 到账接口的幂等、金额与孤儿规则 ----

func TestAmountMismatchRecordsNothing(t *testing.T) {
	_, h := newHandler(t, 1000)
	createOrder(t, h, "o1", 5000)

	for i := 0; i < 2; i++ {
		rec := pay(t, h, "o1", "txn-bad", 4999, 1500)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("mismatch attempt %d status = %d, want 422", i, rec.Code)
		}
	}
	got := getOrder(t, h, "o1")
	if got.State != StateCreated || got.Version != 1 || len(got.OrphanedPayments) != 0 {
		t.Fatalf("mismatch mutated order: %+v", got)
	}
	recHist := doRequest(t, h, "GET", "/orders/o1/history", nil, nil)
	if len(decode[historyResponse](t, recHist).History) != 0 {
		t.Fatalf("mismatch wrote history")
	}
}

func TestDuplicatePaymentIsIdempotent(t *testing.T) {
	_, h := newHandler(t, 1000)
	createOrder(t, h, "o1", 5000)

	first := pay(t, h, "o1", "txn-1", 5000, 1100)
	if first.Code != http.StatusOK {
		t.Fatalf("first pay: %s", first.Body.String())
	}
	// 同一 txn 再来，订单此刻已是 PAID：duplicate，版本与 ETag 不变
	second := pay(t, h, "o1", "txn-1", 5000, 1100)
	if second.Code != http.StatusOK || second.Header().Get("ETag") != `"2"` {
		t.Fatalf("duplicate pay status=%d etag=%q", second.Code, second.Header().Get("ETag"))
	}
	if r := decode[paymentResponse](t, second); r.Result != "duplicate" || r.Order.Version != 2 {
		t.Fatalf("duplicate response = %+v", r)
	}
}

func TestDuplicateOrphanedTxnStaysDuplicate(t *testing.T) {
	_, h := newHandler(t, 1000)
	createOrder(t, h, "o1", 5000)
	if rec := runCmd(t, h, "o1", "cancel", `"1"`); rec.Code != http.StatusOK {
		t.Fatalf("cancel: %s", rec.Body.String())
	}

	first := pay(t, h, "o1", "txn-x", 5000, 1500)
	if r := decode[paymentResponse](t, first); r.Result != "orphaned" {
		t.Fatalf("first = %s", first.Body.String())
	}
	second := pay(t, h, "o1", "txn-x", 5000, 1500)
	if r := decode[paymentResponse](t, second); r.Result != "duplicate" {
		t.Fatalf("second = %s, want duplicate", second.Body.String())
	}
	got := getOrder(t, h, "o1")
	if len(got.OrphanedPayments) != 1 || got.Version != 2 {
		t.Fatalf("duplicate orphan mutated order: %+v", got)
	}
}

func TestOrphanWhenOrderProgressed(t *testing.T) {
	_, h := newHandler(t, 1000)
	createOrder(t, h, "o1", 5000)
	if rec := pay(t, h, "o1", "txn-1", 5000, 1100); rec.Code != http.StatusOK {
		t.Fatalf("pay: %s", rec.Body.String())
	}

	// PAID 状态下来了一笔新的 txn：order_progressed，状态版本不动
	rec := pay(t, h, "o1", "txn-2", 5000, 1200)
	resp := decode[paymentResponse](t, rec)
	if resp.Result != "orphaned" || resp.Reason != "order_progressed" {
		t.Fatalf("response = %+v", resp)
	}
	if rec.Header().Get("ETag") != `"2"` {
		t.Fatalf("ETag = %q, want %q", rec.Header().Get("ETag"), `"2"`)
	}
	got := getOrder(t, h, "o1")
	if got.State != StatePaid || got.Version != 2 || len(got.OrphanedPayments) != 1 {
		t.Fatalf("order = %+v", got)
	}
	if got.OrphanedPayments[0].Txn != "txn-2" {
		t.Fatalf("orphan = %+v", got.OrphanedPayments[0])
	}
}

// ---- 404 对整组接口统一 ----

func TestUnknownOrderReturns404Everywhere(t *testing.T) {
	_, h := newHandler(t, 1000)
	checks := []struct {
		method string
		path   string
		body   any
		header map[string]string
	}{
		{"GET", "/orders/nope", nil, nil},
		{"POST", "/orders/nope/commands", commandRequest{Command: "cancel"}, map[string]string{"If-Match": `"1"`}},
		{"POST", "/orders/nope/payments", paymentRequest{Txn: "t", AmountCents: 1, PaidAt: 1}, nil},
		{"POST", "/orders/nope/expire", nil, nil},
		{"GET", "/orders/nope/history", nil, nil},
	}
	for _, c := range checks {
		rec := doRequest(t, h, c.method, c.path, c.body, c.header)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s %s status = %d, want 404", c.method, c.path, rec.Code)
		}
		if et := rec.Header().Get("ETag"); et != "" {
			t.Errorf("%s %s unexpectedly set ETag %q", c.method, c.path, et)
		}
	}
}

// ---- 并发：可观察的结果 ----

// 两个带着同一版本号的命令（ship 与 refund，都带版本 2），同时放行：
// 一个 200、一个 412，订单只发生一次状态变化。
func TestConcurrentSameVersionCommands(t *testing.T) {
	_, h := newHandler(t, 1000)
	createOrder(t, h, "o1", 5000)
	if rec := pay(t, h, "o1", "txn-1", 5000, 1100); rec.Code != http.StatusOK {
		t.Fatalf("pay: %s", rec.Body.String())
	}
	if got := getOrder(t, h, "o1"); got.Version != 2 || got.State != StatePaid {
		t.Fatalf("precondition: %+v", got)
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]int, 2)
	for i, cmd := range []string{"ship", "refund"} {
		wg.Add(1)
		go func(idx int, command string) {
			defer wg.Done()
			<-start // 各自“读完版本、尚未写入”后在这里被一起放行
			rec := runCmd(t, h, "o1", command, `"2"`)
			results[idx] = rec.Code
		}(i, cmd)
	}
	close(start)
	wg.Wait()

	found200, found412 := false, false
	for _, code := range results {
		if code == http.StatusOK {
			found200 = true
		}
		if code == http.StatusPreconditionFailed {
			found412 = true
		}
	}
	if !found200 || !found412 {
		t.Fatalf("statuses = %v, want one 200 and one 412", results)
	}
	got := getOrder(t, h, "o1")
	if got.Version != 3 {
		t.Fatalf("version = %d, want 3 (exactly one transition)", got.Version)
	}
	if got.State != StateShipped && got.State != StateRefunded {
		t.Fatalf("state = %s", got.State)
	}
	recHist := doRequest(t, h, "GET", "/orders/o1/history", nil, nil)
	if len(decode[historyResponse](t, recHist).History) != 2 {
		t.Fatalf("history should contain pay + one command only")
	}
}

// 到账与超时取消同时放行：无论谁先落地，最终都是 PAID、孤儿列表为空、
// txn 在历史里只出现一次。两种串行顺序的版本号由另两个测试精确钉住。
func TestConcurrentPaymentAndExpire(t *testing.T) {
	const iterations = 50
	for iter := 0; iter < iterations; iter++ {
		clock, h := newHandler(t, 1000)
		createOrder(t, h, "o1", 5000)
		clock.set(2800)

		start := make(chan struct{})
		var wg sync.WaitGroup
		var payStatus, expireStatus int
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			rec := pay(t, h, "o1", "txn-1", 5000, 2799)
			payStatus = rec.Code
		}()
		go func() {
			defer wg.Done()
			<-start
			rec := expire(t, h, "o1")
			expireStatus = rec.Code
		}()
		close(start)
		wg.Wait()

		if payStatus != http.StatusOK || expireStatus != http.StatusOK {
			t.Fatalf("iter %d: statuses pay=%d expire=%d, both want 200", iter, payStatus, expireStatus)
		}
		got := getOrder(t, h, "o1")
		if got.State != StatePaid {
			t.Fatalf("iter %d: final state = %s, want PAID", iter, got.State)
		}
		if len(got.OrphanedPayments) != 0 {
			t.Fatalf("iter %d: orphans = %+v, want empty", iter, got.OrphanedPayments)
		}
		if got.Version != 2 && got.Version != 3 {
			t.Fatalf("iter %d: version = %d, want 2 (pay first) or 3 (expire first)", iter, got.Version)
		}
		hist := decode[historyResponse](t, doRequest(t, h, "GET", "/orders/o1/history", nil, nil)).History
		payEntries := 0
		for _, e := range hist {
			if e.Command == "pay" {
				payEntries++
			}
		}
		if payEntries != 1 {
			t.Fatalf("iter %d: pay entries in history = %d, want 1; history=%+v", iter, payEntries, hist)
		}
		// 同一 txn 再到一次必然是 duplicate，证明幂等表无重复
		dup := decode[paymentResponse](t, pay(t, h, "o1", "txn-1", 5000, 2799))
		if dup.Result != "duplicate" {
			t.Fatalf("iter %d: repeat txn result = %q, want duplicate", iter, dup.Result)
		}
	}
}

// 先 expire 后 pay：版本 3，历史含取消与复活两条。
func TestExpireThenPaySerialOrdering(t *testing.T) {
	clock, h := newHandler(t, 1000)
	createOrder(t, h, "o1", 5000)
	clock.set(2800)
	exp := decode[expireResponse](t, expire(t, h, "o1"))
	if exp.Result != "expired" || exp.Order.Version != 2 {
		t.Fatalf("expire = %+v", exp)
	}
	clock.set(2805)
	payResp := decode[paymentResponse](t, pay(t, h, "o1", "txn-1", 5000, 2799))
	if payResp.Result != "revived" || payResp.Order.Version != 3 {
		t.Fatalf("pay = %+v", payResp)
	}
	hist := decode[historyResponse](t, doRequest(t, h, "GET", "/orders/o1/history", nil, nil)).History
	if len(hist) != 2 || hist[0].Command != "expire" || hist[1].Command != "pay" {
		t.Fatalf("history = %+v, want expire then pay", hist)
	}
}

// 先 pay 后 expire：版本 2，只有一条变化，expire 返回 noop。
func TestPayThenExpireSerialOrdering(t *testing.T) {
	clock, h := newHandler(t, 1000)
	createOrder(t, h, "o1", 5000)
	clock.set(2800)
	payResp := decode[paymentResponse](t, pay(t, h, "o1", "txn-1", 5000, 2799))
	if payResp.Result != "accepted" || payResp.Order.Version != 2 {
		t.Fatalf("pay = %+v", payResp)
	}
	exp := decode[expireResponse](t, expire(t, h, "o1"))
	if exp.Result != "noop" || exp.Order.Version != 2 {
		t.Fatalf("expire = %+v", exp)
	}
	hist := decode[historyResponse](t, doRequest(t, h, "GET", "/orders/o1/history", nil, nil)).History
	if len(hist) != 1 || hist[0].Command != "pay" {
		t.Fatalf("history = %+v, want single pay entry", hist)
	}
}

func TestExpireNoopOnAlreadyCanceled(t *testing.T) {
	_, h := newHandler(t, 1000)
	createOrder(t, h, "o1", 5000)
	if rec := runCmd(t, h, "o1", "cancel", `"1"`); rec.Code != http.StatusOK {
		t.Fatalf("cancel: %s", rec.Body.String())
	}
	rec := expire(t, h, "o1")
	if rec.Code != http.StatusOK {
		t.Fatalf("expire status = %d", rec.Code)
	}
	resp := decode[expireResponse](t, rec)
	if resp.Result != "noop" || resp.Order.Version != 2 || resp.Order.CancelReason != "customer" {
		t.Fatalf("expire on canceled = %+v", resp)
	}
}

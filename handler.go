package orderstatemachine

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// ---- 请求 / 响应 DTO（JSON 键统一 snake_case，与请求体字段同名）----

type createOrderRequest struct {
	ID          string `json:"id"`
	AmountCents int64  `json:"amount_cents"`
}

type commandRequest struct {
	Command string `json:"command"`
}

type paymentRequest struct {
	Txn         string `json:"txn"`
	AmountCents int64  `json:"amount_cents"`
	PaidAt      int64  `json:"paid_at"`
}

type orderResponse struct {
	ID               string          `json:"id"`
	AmountCents      int64           `json:"amount_cents"`
	State            State           `json:"state"`
	Version          int             `json:"version"`
	CancelReason     string          `json:"cancel_reason"`
	OrphanedPayments []OrphanPayment `json:"orphaned_payments"`
}

type commandResponse struct {
	Result string        `json:"result"`
	Order  orderResponse `json:"order"`
}

type conflictResponse struct {
	Error           string   `json:"error"`
	AllowedCommands []string `json:"allowed_commands"`
}

type paymentResponse struct {
	Result string        `json:"result"`
	Reason string        `json:"reason,omitempty"`
	Order  orderResponse `json:"order"`
}

type expireResponse struct {
	Result string        `json:"result"`
	Order  orderResponse `json:"order"`
}

type historyResponse struct {
	OrderID string         `json:"order_id"`
	History []HistoryEntry `json:"history"`
}

type errorResponse struct {
	Error string `json:"error"`
}

// Handler 聚合存储与时钟。NewHandler 接收返回当前 Unix 秒的函数，
// 处理器内部不直接接触 wall clock，时间完全由测试决定。
type Handler struct {
	store *Store
	now   func() int64
}

// NewHandler 构造可直接交给 http 处理的 Handler（验收时无需监听端口）。
func NewHandler(now func() int64) http.Handler {
	h := &Handler{
		store: NewStore(now),
		now:   now,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /orders", h.createOrder)
	mux.HandleFunc("GET /orders/{id}", h.getOrder)
	mux.HandleFunc("POST /orders/{id}/commands", h.runCommand)
	mux.HandleFunc("POST /orders/{id}/payments", h.addPayment)
	mux.HandleFunc("POST /orders/{id}/expire", h.expire)
	mux.HandleFunc("GET /orders/{id}/history", h.getHistory)
	return mux
}

// etag 把版本号渲染成加双引号的字符串，如 2 -> `"2"`。
func etag(version int) string {
	return fmt.Sprintf("\"%d\"", version)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, errorResponse{Error: code})
}

func toOrderResponse(o *Order) orderResponse {
	return orderResponse{
		ID:               o.ID,
		AmountCents:      o.AmountCents,
		State:            o.State,
		Version:          o.Version,
		CancelReason:     o.CancelReason,
		OrphanedPayments: append([]OrphanPayment(nil), o.Orphans...),
	}
}

// parseIfMatch 解析 If-Match 头。
// 缺失返回 ("", false)；存在但无法解析成版本号返回 ok=false 由调用方判 412。
// 规格规定 ETag 是加双引号的版本号，因此这里只接受裸整数或带双引号的整数。
func parseIfMatch(h http.Header) (int, bool, bool) {
	raw := h.Get("If-Match")
	if raw == "" {
		return 0, false, false
	}
	trimmed := strings.TrimSpace(raw)
	trimmed = strings.TrimPrefix(trimmed, "\"")
	trimmed = strings.TrimSuffix(trimmed, "\"")
	v, err := strconv.Atoi(trimmed)
	if err != nil {
		return 0, true, false
	}
	return v, true, true
}

func (h *Handler) createOrder(w http.ResponseWriter, r *http.Request) {
	var req createOrderRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json")
		return
	}
	if req.ID == "" {
		writeError(w, http.StatusBadRequest, "missing_id")
		return
	}
	o, err := h.store.Create(req.ID, req.AmountCents)
	if err != nil {
		if errors.Is(err, errAlreadyExists) {
			writeError(w, http.StatusConflict, "order_already_exists")
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error")
		return
	}
	w.Header().Set("ETag", etag(o.Version))
	writeJSON(w, http.StatusCreated, toOrderResponse(o))
}

func (h *Handler) getOrder(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	o, err := h.store.Get(id)
	if err != nil {
		writeError(w, http.StatusNotFound, "order_not_found")
		return
	}
	w.Header().Set("ETag", etag(o.Version))
	writeJSON(w, http.StatusOK, toOrderResponse(o))
}

func (h *Handler) runCommand(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	var req commandRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json")
		return
	}
	// 命令取值先做白名单校验：未知命令一律 422。
	if !isKnownCommand(req.Command) {
		writeError(w, http.StatusUnprocessableEntity, "unknown_command")
		return
	}

	expected, present, ok := parseIfMatch(r.Header)
	if !present {
		writeError(w, http.StatusPreconditionRequired, "if_match_required")
		return
	}
	if !ok {
		writeError(w, http.StatusPreconditionFailed, "invalid_if_match")
		return
	}

	o, err := h.store.Command(id, req.Command, expected)
	if err != nil {
		switch {
		case errors.Is(err, errNotFound):
			writeError(w, http.StatusNotFound, "order_not_found")
		case errors.Is(err, errVersion):
			// 版本比较先于流转检查：过期版本 + 非法命令也落到这里。
			writeError(w, http.StatusPreconditionFailed, "version_mismatch")
		default:
			var conflict *conflictError
			if errors.As(err, &conflict) {
				writeJSON(w, http.StatusConflict, conflictResponse{
					Error:           "invalid_transition",
					AllowedCommands: conflict.allowed,
				})
				return
			}
			writeError(w, http.StatusInternalServerError, "internal_error")
		}
		return
	}
	w.Header().Set("ETag", etag(o.Version))
	writeJSON(w, http.StatusOK, commandResponse{Result: "ok", Order: toOrderResponse(o)})
}

func (h *Handler) addPayment(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req paymentRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json")
		return
	}
	res, err := h.store.Payment(id, PaymentInput{
		Txn:         req.Txn,
		AmountCents: req.AmountCents,
		PaidAt:      req.PaidAt,
	})
	if err != nil {
		switch {
		case errors.Is(err, errNotFound):
			writeError(w, http.StatusNotFound, "order_not_found")
		case errors.Is(err, errAmount):
			writeError(w, http.StatusUnprocessableEntity, "amount_mismatch")
		default:
			writeError(w, http.StatusInternalServerError, "internal_error")
		}
		return
	}
	// duplicate 与 orphaned 不改变版本，ETag 保持不变；accepted/revived 版本 +1。
	w.Header().Set("ETag", etag(res.Order.Version))
	writeJSON(w, http.StatusOK, paymentResponse{
		Result: res.Outcome,
		Reason: res.Reason,
		Order:  toOrderResponse(res.Order),
	})
}

func (h *Handler) expire(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	res, err := h.store.Expire(id)
	if err != nil {
		if errors.Is(err, errNotFound) {
			writeError(w, http.StatusNotFound, "order_not_found")
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error")
		return
	}
	if res.Outcome == "too_early" {
		writeError(w, http.StatusConflict, "expire_too_early")
		return
	}
	w.Header().Set("ETag", etag(res.Order.Version))
	writeJSON(w, http.StatusOK, expireResponse{Result: res.Outcome, Order: toOrderResponse(res.Order)})
}

func (h *Handler) getHistory(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	hist, err := h.store.History(id)
	if err != nil {
		writeError(w, http.StatusNotFound, "order_not_found")
		return
	}
	writeJSON(w, http.StatusOK, historyResponse{OrderID: id, History: hist})
}

// isKnownCommand 是用户命令白名单，与流转表的键保持一致。
func isKnownCommand(cmd string) bool {
	switch cmd {
	case "cancel", "ship", "complete", "refund":
		return true
	default:
		return false
	}
}

package api

import (
	"encoding/json"
	"net/http"

	"vm-assistant/gateway/internal/provider"
)

// Envelope قالب یکنواخت تمام پاسخ‌های HTTP در Gateway مطابق قرارداد OpenAPI است.
type Envelope struct {
	RequestID      string     `json:"request_id"`
	Status         string     `json:"status"` // succeeded | pending | failed
	Result         any        `json:"result,omitempty"`
	Error          *ErrorBody `json:"error,omitempty"`
	ProviderTaskID string     `json:"provider_task_id,omitempty"`
	DurationMS     int64      `json:"duration_ms"`
}

// ErrorBody ساختار استاندارد خطا در خروجی JSON.
type ErrorBody struct {
	Code      provider.ErrorCode `json:"code"`
	Message   string             `json:"message"`
	Retryable bool               `json:"retryable"`
}

func writeJSON(w http.ResponseWriter, statusCode int, payload Envelope) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeSuccess(w http.ResponseWriter, statusCode int, reqID string, result any, taskID string, durationMS int64) {
	writeJSON(w, statusCode, Envelope{
		RequestID:      reqID,
		Status:         string(provider.OpSucceeded),
		Result:         result,
		ProviderTaskID: taskID,
		DurationMS:     durationMS,
	})
}

func writeError(w http.ResponseWriter, reqID string, err error, result any, durationMS int64) {
	pe, ok := provider.AsProviderError(err)
	if !ok {
		// جلوگیری از نشت خطای خام داخلی یا هایپروایزر به کلاینت
		pe = provider.NewError(provider.ErrInternal, "internal gateway error", false, err)
	}

	writeJSON(w, httpStatusForCode(pe.Code), Envelope{
		RequestID: reqID,
		Status:    string(provider.OpFailed),
		Result:    result,
		Error: &ErrorBody{
			Code:      pe.Code,
			Message:   pe.Message,
			Retryable: pe.Retryable,
		},
		DurationMS: durationMS,
	})
}

// httpStatusForCode هر ۱۲ کد خطای استاندارد Gateway را به کد وضعیت HTTP متناظر نگاشت می‌کند.
func httpStatusForCode(code provider.ErrorCode) int {
	switch code {
	case provider.ErrVMNotFound, provider.ErrTemplateNotFound:
		return http.StatusNotFound
	case provider.ErrInvalidState, provider.ErrNameConflict:
		return http.StatusConflict
	case provider.ErrAuthFailed:
		return http.StatusUnauthorized
	case provider.ErrPolicyDenied, provider.ErrApprovalRequired, provider.ErrProviderReadOnly:
		return http.StatusForbidden
	case provider.ErrQuotaExceeded:
		return http.StatusUnprocessableEntity
	case provider.ErrTimeout:
		return http.StatusGatewayTimeout
	case provider.ErrProviderUnavailable:
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

func writeOpResult(w http.ResponseWriter, reqID string, res *provider.OpResult, fallbackDurationMS int64) {
	writeOpResultStatus(w, http.StatusOK, reqID, res, fallbackDurationMS)
}

func writeOpResultStatus(w http.ResponseWriter, successCode int, reqID string, res *provider.OpResult, fallbackDurationMS int64) {
	if res == nil {
		writeSuccess(w, successCode, reqID, nil, "", fallbackDurationMS)
		return
	}

	duration := res.DurationMS
	if duration == 0 {
		duration = fallbackDurationMS
	}

	statusCode := successCode
	status := string(provider.OpSucceeded)
	if res.State == provider.OpPending {
		statusCode = http.StatusAccepted
		status = string(provider.OpPending)
	}

	writeJSON(w, statusCode, Envelope{
		RequestID:      reqID,
		Status:         status,
		Result:         res,
		ProviderTaskID: res.TaskID,
		DurationMS:     duration,
	})
}

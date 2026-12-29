package behavior

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// ErrResponseBodyLimit marks a response that exceeded the caller's byte budget.
var ErrResponseBodyLimit = k0rdent.ErrResponseBodyLimit

// RetryPolicy bounds how often a safe read is retried, how long one attempt may
// take including its body, and how long a Retry-After header may hold a retry off.
type RetryPolicy struct {
	// Retries caps additional read attempts. Zero leaves one attempt.
	Retries int
	// AttemptTimeout bounds a read attempt, including reading its body.
	AttemptTimeout time.Duration
	MaxRetryAfter  time.Duration
}

// DefaultRetryPolicy retries a read twice, allows 30 seconds per attempt and waits
// at most a minute for a Retry-After.
func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{Retries: 2, AttemptTimeout: 30 * time.Second, MaxRetryAfter: time.Minute}
}

// Validate reports a negative retry count or maximum retry delay, or an attempt
// timeout that is not positive.
func (p RetryPolicy) Validate() error {
	if p.Retries < 0 || p.AttemptTimeout <= 0 || p.MaxRetryAfter < 0 {
		return errors.New("retry count and maximum retry delay must be nonnegative and attempt timeout must be positive")
	}
	return nil
}

// Response is the raw answer of an operation. Its body is read and closed inside
// the attempt budget, and it records the method that reached the transport.
type Response struct {
	HTTP *http.Response
	Body []byte

	incomplete bool
	method     string
}

// HTTPResult returns the raw response and its undecoded body, both nil when no
// answer was read.
func (r Response) HTTPResult() (*http.Response, []byte) {
	return r.HTTP, r.Body
}

// Connect builds the wire client and applies its timeout override to reads.
// An invalid policy, endpoint or client option is an error.
func Connect(endpoint string, policy RetryPolicy, options ...k0rdent.Option) (*k0rdent.Client, RetryPolicy, error) {
	if err := policy.Validate(); err != nil {
		return nil, RetryPolicy{}, err
	}
	client, timeout, err := k0rdent.NewForSDK(endpoint, options...)
	if err != nil {
		return nil, RetryPolicy{}, err
	}
	wire, ok := client.ClientInterface.(*k0rdent.Client)
	if !ok {
		return nil, RetryPolicy{}, errors.New("generated client did not provide its HTTP pipeline")
	}
	if timeout != nil {
		policy.AttemptTimeout = min(policy.AttemptTimeout, *timeout)
	}
	return wire, policy, nil
}

// Call sends one request and decodes the answer, which must have one of the given
// statuses.
func Call[T any](ctx context.Context, policy RetryPolicy, method, operation string, send func(context.Context) (*http.Response, error), statuses ...int) (T, error) {
	response, err := Send(ctx, policy, method, operation, send)
	if err != nil {
		var zero T
		return zero, err
	}
	return Decode[T](response, operation, statuses...)
}

// CallJSON encodes input as JSON, sends it and decodes the reply. A failed encode
// becomes a request error and nothing is sent.
func CallJSON[T any](ctx context.Context, policy RetryPolicy, method, operation string, input any, send func(context.Context, io.Reader) (*http.Response, error), statuses ...int) (T, error) {
	body, err := json.Marshal(input)
	if err != nil {
		var zero T
		return zero, k0rdent.NewRequestError(operation, fmt.Errorf("encode request: %w", err))
	}
	return Call[T](ctx, policy, method, operation, func(ctx context.Context) (*http.Response, error) {
		return send(ctx, bytes.NewReader(body))
	}, statuses...)
}

// WithoutBody prepares a request that omits its optional body. It drops the
// media type, which would otherwise announce JSON that never arrives. The
// caller's editors run after it.
func WithoutBody(edits []k0rdent.RequestEditorFn) []k0rdent.RequestEditorFn {
	return append([]k0rdent.RequestEditorFn{func(_ context.Context, req *http.Request) error {
		req.Header.Del("Content-Type")
		return nil
	}}, edits...)
}

// Send reads and closes every response inside the attempt budget. send builds
// and authenticates each attempt, so a repeated read gets a current token.
// A zero policy gives the configured transport one attempt in the caller's context.
func Send(ctx context.Context, policy RetryPolicy, method, operation string, send func(context.Context) (*http.Response, error)) (Response, error) {
	return SendWithBodyLimit(ctx, policy, method, operation, 0, send)
}

// SendWithBodyLimit rejects a body after reading at most one byte beyond a positive limit.
func SendWithBodyLimit(ctx context.Context, policy RetryPolicy, method, operation string, maxBodyBytes int64,
	send func(context.Context) (*http.Response, error)) (Response, error) {
	response, err := exchange(ctx, policy, method, operation, maxBodyBytes, send)
	if err != nil {
		return Response{}, err
	}
	return response, nil
}

// Exchange preserves complete refusal responses for the caller's error policy.
func Exchange(ctx context.Context, policy RetryPolicy, method, operation string, send func(context.Context) (*http.Response, error)) (Response, error) {
	return exchange(ctx, policy, method, operation, 0, send)
}

func exchange(ctx context.Context, policy RetryPolicy, method, operation string, maxBodyBytes int64,
	send func(context.Context) (*http.Response, error)) (Response, error) {
	ctx = k0rdent.WithRequestOperation(ctx, operation)
	remaining := max(0, policy.Retries)
	// Writes, including creates, use the caller's operation deadline.
	var timeout time.Duration
	if isRead(method) {
		timeout = policy.AttemptTimeout
	}
	backoff := 200 * time.Millisecond
	var lastAPIError *k0rdent.APIError
	var lastFailure error
	for {
		if err := ctx.Err(); err != nil {
			return Response{}, operationError(operation, withLastAPIError(withFailureIDs(err, lastFailure), lastAPIError))
		}
		response, retryable, err := attempt(ctx, timeout, operation, maxBodyBytes, send)
		if err == nil {
			return response, nil
		}
		if apiErr := completeResponseError(response, err); apiErr != nil {
			lastAPIError = apiErr
		} else {
			err = withLastAPIError(err, lastAPIError)
		}
		actualMethod := response.method
		if actualMethod == "" && response.HTTP != nil && response.HTTP.Request != nil {
			actualMethod = response.HTTP.Request.Method
		}
		if actualMethod == "" {
			actualMethod = method
		}
		if remaining == 0 || operation == "getClusterKubeconfig" || !retryable || !isRead(actualMethod) {
			return completeAnswer(response), operationError(operation, err)
		}
		if delayErr := waitForRetry(ctx, response.HTTP, backoff, policy.MaxRetryAfter, err); delayErr != nil {
			return completeAnswer(response), operationError(operation, delayErr)
		}
		lastFailure = err
		remaining--
		backoff = min(backoff*2, 2*time.Second)
	}
}

// isRead reports whether method only reads.
// Only reads get the per-attempt timeout and can be retried. Writes run once,
// to the caller's deadline.
func isRead(method string) bool {
	return method == http.MethodGet || method == http.MethodHead
}

func completeAnswer(response Response) Response {
	if response.HTTP == nil || response.incomplete || response.HTTP.StatusCode/100 == 2 {
		return Response{}
	}
	return response
}

// Result pairs the decoded value with the answer it came from, so a caller can
// inspect a refusal body after a failed decode.
type Result[T any] struct {
	Answer Response
	Value  T

	decoded bool
}

// Decoded reports whether the answer was decoded into Value.
func (r Result[T]) Decoded() bool { return r.decoded }

// Receive exchanges the request and decodes the answer, keeping the answer in the
// result even when the status check or the decode fails.
func Receive[T any](ctx context.Context, policy RetryPolicy, method, operation string, status int,
	send func(context.Context) (*http.Response, error), additionalStatuses ...int) (Result[T], error) {
	answer, err := Exchange(ctx, policy, method, operation, send)
	result := Result[T]{Answer: answer}
	if err != nil {
		return result, err
	}
	result.Value, err = Decode[T](answer, operation, append([]int{status}, additionalStatuses...)...)
	result.decoded = err == nil
	return result, err
}

// A broken body supplies HTTP metadata but cannot replace an earlier
// complete error response when the read runs out of retries.
func completeResponseError(response Response, err error) *k0rdent.APIError {
	var apiErr *k0rdent.APIError
	if !response.incomplete && errors.As(err, &apiErr) && apiErr.StatusCode != 0 && apiErr.StatusCode/100 != 2 {
		return apiErr
	}
	return nil
}

func withLastAPIError(cause error, last *k0rdent.APIError) error {
	if last == nil {
		return cause
	}
	attempt, _ := k0rdent.RequestFailureIDs(cause)
	if attempt.ID != "" && attempt.ID == last.Attempt.ID && attempt.Number > last.Attempt.Number {
		answer := *last
		answer.LastIncompleteAttempt = attempt.Number
		return errors.Join(&answer, cause)
	}
	return errors.Join(last, cause)
}

func waitForRetry(ctx context.Context, response *http.Response, backoff, maxRetryAfter time.Duration, cause error) error {
	delay := backoff
	if half := backoff / 2; half > 0 {
		if jitter, err := rand.Int(rand.Reader, big.NewInt(int64(half))); err == nil {
			delay = half + time.Duration(jitter.Int64())
		}
	}
	if response != nil {
		after, _ := ParseRetryAfter(response.Header.Get("Retry-After"), time.Now())
		if after > maxRetryAfter {
			return cause
		}
		delay = max(delay, after)
	}
	if deadline, ok := ctx.Deadline(); ok && delay >= time.Until(deadline) {
		return fmt.Errorf("retry delay exceeds caller deadline: %w", cause)
	}
	if err := pause(ctx, delay); err != nil {
		return errors.Join(err, cause)
	}
	return nil
}

func operationError(operation string, cause error) error {
	var responseError *k0rdent.APIError
	if errors.As(cause, &responseError) {
		return fmt.Errorf("%s: %w", operation, cause)
	}
	return k0rdent.NewRequestError(operation, cause)
}

func attempt(ctx context.Context, timeout time.Duration, operation string, maxBodyBytes int64,
	send func(context.Context) (*http.Response, error)) (Response, bool, error) {
	attemptCtx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		attemptCtx, cancel = context.WithTimeoutCause(ctx, timeout, k0rdent.ErrAttemptTimeout)
		defer cancel()
	}
	attemptCtx, requestMethod := k0rdent.TrackRequestMethod(attemptCtx)
	resp, err := send(attemptCtx)
	if err != nil {
		retryable, failure := attemptFailure(ctx, attemptCtx, err, resp == nil && isTransportFailure(err))
		return Response{method: requestMethod()}, retryable, failure
	}
	if resp == nil {
		return Response{method: requestMethod()}, false, errors.New("HTTP client returned no response")
	}
	body, readErr := readAttemptBody(resp, maxBodyBytes)
	response := Response{HTTP: resp, incomplete: readErr != nil, method: requestMethod()}
	// A valid JSON prefix alone cannot establish that the service sent a
	// complete error envelope.
	if readErr == nil {
		response.Body = body
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return errorAnswer(ctx, attemptCtx, response, readErr, operation)
	}
	// A fully read success is authoritative even if the context has ended.
	if readErr != nil {
		retryable, failure := attemptFailure(ctx, attemptCtx, readErr, true)
		metadata := apiError(response, operation)
		return response, retryable, errors.Join(metadata, failure)
	}
	return response, false, nil
}

// readAttemptBody reads resp's body, up to maxBodyBytes when that is set,
// and closes it. A read error, including a body over the limit, means the
// response was incomplete.
func readAttemptBody(resp *http.Response, maxBodyBytes int64) ([]byte, error) {
	if resp.Body == nil {
		return nil, nil
	}
	reader := io.Reader(resp.Body)
	if maxBodyBytes > 0 {
		reader = io.LimitReader(resp.Body, maxBodyBytes+1)
	}
	body, readErr := io.ReadAll(reader)
	if readErr == nil && maxBodyBytes > 0 && int64(len(body)) > maxBodyBytes {
		readErr = fmt.Errorf("response body exceeds %d byte limit: %w", maxBodyBytes, ErrResponseBodyLimit)
	}
	_ = resp.Body.Close() // Read errors determine whether the response was complete.
	return body, readErr
}

// errorAnswer decides an attempt the service answered with a status outside
// 2xx: whether a retry may replace the answer, and the error it returns. Once
// ctx has ended, only a final readback's complete, non-retryable answer is
// returned as the service's answer alone.
func errorAnswer(ctx, attemptCtx context.Context, response Response, readErr error, operation string) (Response, bool, error) {
	status := response.HTTP.StatusCode
	retryable := !errors.Is(readErr, ErrResponseBodyLimit) &&
		(status == http.StatusTooManyRequests || isTransientStatus(status))
	var err error = apiError(response, operation)
	finalRefusal := readErr == nil && !retryable && recordFinalRefusal(ctx)
	if cause := ctx.Err(); cause != nil {
		if finalRefusal {
			return response, false, err // A final readback's complete answer.
		}
		return response, false, errors.Join(cause, err, readErr)
	}
	if readErr != nil {
		_, cause := attemptFailure(ctx, attemptCtx, readErr, retryable)
		err = errors.Join(err, cause)
	}
	return response, retryable, err
}

func isTransientStatus(status int) bool {
	switch status {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func isTransportFailure(err error) bool {
	var apiErr *k0rdent.APIError
	var transportErr *url.Error
	return errors.As(err, &transportErr) && (!errors.As(err, &apiErr) || apiErr.StatusCode == 0)
}

func attemptFailure(ctx, attemptCtx context.Context, cause error, retryable bool) (bool, error) {
	switch {
	case errors.Is(cause, k0rdent.ErrTokenMint), errors.Is(cause, ErrResponseBodyLimit):
		return false, cause
	case ctx.Err() != nil:
		canceled := ctx.Err()
		if completeResponseError(Response{}, cause) == nil {
			return false, withFailureIDs(canceled, cause)
		}
		// A caller's transport can return the platform's earlier error after an interrupted retry wait.
		if errors.Is(cause, canceled) {
			return false, cause
		}
		return false, errors.Join(cause, canceled)
	case errors.Is(context.Cause(attemptCtx), k0rdent.ErrAttemptTimeout):
		return true, withFailureIDs(k0rdent.ErrAttemptTimeout, cause)
	default:
		return retryable, cause
	}
}

func withFailureIDs(err, cause error) error {
	attempt, id := k0rdent.RequestFailureIDs(cause)
	return k0rdent.WithRequestFailure(err, attempt, id)
}

// ParseRetryAfter reads a Retry-After header given as seconds or as an HTTP date
// and reports whether it understood the value. An over-long delay is capped at the
// largest representable Go duration.
func ParseRetryAfter(header string, now time.Time) (time.Duration, bool) {
	const maxSeconds = uint64(math.MaxInt64 / time.Second)
	header = strings.TrimSpace(header)
	// Preserve Terraform's tolerance of a leading plus sign.
	digits := strings.TrimPrefix(header, "+")
	if digits != "" && strings.Trim(digits, "0123456789") == "" {
		seconds, err := strconv.ParseUint(digits, 10, 64)
		if err != nil || seconds > maxSeconds {
			return time.Duration(math.MaxInt64), true
		}
		return time.Duration(seconds) * time.Second, true
	}
	if date, err := http.ParseTime(header); err == nil {
		return max(0, date.Sub(now)), true
	}
	return 0, false
}

// Decode requires one of the given statuses and a JSON content type, then
// unmarshals the body. An unreadable 2xx returns an *APIError with a sanitized
// *k0rdent.ResponseDecodeError.
func Decode[T any](response Response, operation string, statuses ...int) (T, error) {
	var zero T
	if err := ExpectStatus(response, operation, statuses...); err != nil {
		return zero, err
	}
	if !k0rdent.IsJSONMediaType(response.HTTP.Header.Get("Content-Type")) {
		return zero, decodeError(response, operation, k0rdent.ResponseDecodeError{Kind: k0rdent.DecodeContentType})
	}
	value := new(T)
	if err := json.Unmarshal(response.Body, &value); err != nil {
		return zero, decodeError(response, operation, classifyJSONError(err))
	}
	if value == nil {
		return zero, decodeError(response, operation, k0rdent.ResponseDecodeError{Kind: k0rdent.DecodeJSONNull})
	}
	return *value, nil
}

func decodeError(response Response, operation string, cause k0rdent.ResponseDecodeError) *k0rdent.APIError {
	if response.HTTP.StatusCode/100 != 2 {
		return apiError(response, operation)
	}
	return k0rdent.NewAPIErrorForDecode(response.HTTP, operation, cause)
}

func classifyJSONError(err error) k0rdent.ResponseDecodeError {
	if syntax, ok := errors.AsType[*json.SyntaxError](err); ok && syntax != nil {
		return k0rdent.ResponseDecodeError{Kind: k0rdent.DecodeJSONSyntax, Offset: syntax.Offset}
	}
	if mismatch, ok := errors.AsType[*json.UnmarshalTypeError](err); ok && mismatch != nil {
		cause := k0rdent.ResponseDecodeError{Kind: k0rdent.DecodeJSONType, Offset: mismatch.Offset}
		if mismatch.Type != nil {
			cause.ExpectedKind = mismatch.Type.Kind()
		}
		return cause
	}
	return k0rdent.ResponseDecodeError{Kind: k0rdent.DecodeJSONValue}
}

// ExpectStatus reports an *APIError unless the response carries one of the given
// statuses. A missing response fails the check.
func ExpectStatus(response Response, operation string, statuses ...int) error {
	if response.HTTP == nil || !slices.Contains(statuses, response.HTTP.StatusCode) {
		return apiError(response, operation)
	}
	return nil
}

const maxCredentialErrorBodyBytes = 1 << 20

func apiError(response Response, operation string) *k0rdent.APIError {
	if operation != "getClusterKubeconfig" {
		return k0rdent.NewAPIErrorForOperation(response.HTTP, response.Body, operation)
	}
	failure := k0rdent.NewAPIErrorForOperation(response.HTTP, nil, operation)
	if len(response.Body) == 0 || len(response.Body) > maxCredentialErrorBodyBytes {
		return failure
	}
	var envelope struct {
		Error *struct {
			Code      *int    `json:"code"`
			Message   *string `json:"message"`
			RequestID *string `json:"requestId"`
		} `json:"error"`
	}
	decoder := json.NewDecoder(io.LimitReader(bytes.NewReader(response.Body), maxCredentialErrorBodyBytes+1))
	if err := decoder.Decode(&envelope); err != nil || envelope.Error == nil ||
		envelope.Error.Code == nil || envelope.Error.Message == nil {
		return failure
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return failure
	}
	failure.Envelope = k0rdent.EnvelopeContract
	failure.Code = *envelope.Error.Code
	if envelope.Error.RequestID != nil && *envelope.Error.RequestID != "" {
		failure.RequestID = *envelope.Error.RequestID
	}
	return failure
}

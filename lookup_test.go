package dingconnect

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// Tests for how Pay treats GetAccountLookup's answer.
//
// Only a lookup that SUCCEEDED without naming exactly one operator is
// inconclusive and may fall back to discovery. Every lookup error -- a revoked
// key, a transport fault, a deadline, RateLimited -- stops the payment before
// any catalogue fetch or transfer. Response bodies below are the live API's
// (go-dingconnect CLAUDE.md, The Wire Contract).

const (
	lookupAuthFailedBody = `{"ResultCode":4,"ErrorCodes":[{"Code":"AuthenticationFailed","Context":null}]}`
	lookupRateLimitBody  = `{"Items":[],"ResultCode":5,"ErrorCodes":[{"Code":"RateLimited","Context":null}]}`
	lookupParamMissing   = `{"Items":[],"ResultCode":4,"ErrorCodes":[{"Code":"ParameterMissing","Context":"AccountNumber"}]}`
	lookupNearestBody    = `{"CountryIso":"AR","AccountNumberNormalized":"5491112345678","Items":[],"ResultCode":2,"ErrorCodes":[{"Code":"NearestMatch","Context":null}]}`
	lookupEmptyBody      = `{"Items":[],"ResultCode":1,"ErrorCodes":[]}`
)

// noPins is pinnedRequest with nothing pinned: the declared-amount payment a
// survey makes when it names no operators.
func noPins() PayRequest {
	req := pinnedRequest()
	req.Operators = nil
	return req
}

func TestPayLookupFailureStopsBeforeAnyTransfer(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*payAPI)
		req   PayRequest
		code  string // a DingConnect code the error must carry; "" for a transport failure
	}{
		{"auth failed, no pins", func(a *payAPI) { a.lookupResp = &stubResponse{401, lookupAuthFailedBody} }, noPins(), CodeAuthenticationFailed},
		{"auth failed, pinned", func(a *payAPI) { a.lookupResp = &stubResponse{401, lookupAuthFailedBody} }, pinnedRequest(), CodeAuthenticationFailed},
		{"rate limited, no pins", func(a *payAPI) { a.lookupResp = &stubResponse{200, lookupRateLimitBody} }, noPins(), CodeRateLimited},
		// RateLimited may be a per-account fraud rule, so it is never
		// advanced past -- including by discovery after a failed lookup.
		{"rate limited, pinned", func(a *payAPI) { a.lookupResp = &stubResponse{200, lookupRateLimitBody} }, pinnedRequest(), CodeRateLimited},
		{"parameter missing, pinned", func(a *payAPI) { a.lookupResp = &stubResponse{400, lookupParamMissing} }, pinnedRequest(), CodeParameterMissing},
		{"transport fault, pinned", func(a *payAPI) { a.lookupFault = true }, pinnedRequest(), ""},
		{"transport fault, no pins", func(a *payAPI) { a.lookupFault = true }, noPins(), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := newPayAPI()
			api.products = threeOperatorCatalogue()
			api.fallback = ptr(okTransfer("SKU_A", 1000, "ARS"))
			tc.setup(api)

			_, err := api.client(t).Pay(context.Background(), tc.req)
			if err == nil {
				t.Fatal("want an error")
			}
			if _, ok := IsResolutionError(err); ok {
				t.Errorf("err = %v, want the lookup's own error, not a *ResolutionError", err)
			}
			e := asError(err)
			if e == nil {
				t.Fatalf("err = %T %v, want *Error", err, err)
			}
			if e.Path != "/GetAccountLookup" {
				t.Errorf("err came from %s, want /GetAccountLookup", e.Path)
			}
			if tc.code != "" && !e.Has(tc.code) {
				t.Errorf("err = %v, want code %s", err, tc.code)
			}
			if tc.code == "" && e.ResultCode != 0 {
				t.Errorf("ResultCode = %d, want 0 for a transport failure", e.ResultCode)
			}
			if len(api.sends) != 0 || api.productCall != 0 {
				t.Errorf("sends=%v products=%d, want no catalogue fetch and no transfer after a failed lookup",
					api.sentSkus(), api.productCall)
			}
		})
	}
}

func TestPayLookupDeadlineStopsBeforeAnyTransfer(t *testing.T) {
	api := newPayAPI()
	api.products = threeOperatorCatalogue()
	api.fallback = ptr(okTransfer("SKU_A", 1000, "ARS"))
	api.lookupStall = true

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	_, err := api.client(t).Pay(ctx, pinnedRequest())
	if err == nil {
		t.Fatal("want an error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want it to wrap context.DeadlineExceeded", err)
	}
	if e := asError(err); e == nil || e.Path != "/GetAccountLookup" {
		t.Errorf("err = %v, want the lookup's own error", err)
	}
	if len(api.sends) != 0 || api.productCall != 0 {
		t.Errorf("sends=%v products=%d, want none", api.sentSkus(), api.productCall)
	}
}

// TestPayInconclusiveLookupWithPinsRunsDiscovery: the three shapes of a
// successful lookup that does not name one operator.
func TestPayInconclusiveLookupWithPinsRunsDiscovery(t *testing.T) {
	cases := []struct {
		name       string
		resp       stubResponse
		reason     LookupReason
		candidates []string
		message    string
	}{
		{"no operator", stubResponse{200, lookupEmptyBody}, LookupNoOperator, nil, "found no operator"},
		{"several operators", stubResponse{200, twoOperatorLookup}, LookupSeveralOperators, []string{"OPA", "OPB"}, "returned 2 operators (OPA, OPB)"},
		{"nearest match", stubResponse{200, lookupNearestBody}, LookupNearestMatch, nil, "nearest match"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := newPayAPI()
			api.products = threeOperatorCatalogue()
			api.transfers["SKU_A"] = okTransfer("SKU_A", 1000, "ARS")
			resp := tc.resp
			api.lookupResp = &resp

			res, err := api.client(t).Pay(context.Background(), pinnedRequest())
			if err != nil {
				t.Fatalf("Pay: %v", err)
			}
			if res.Resolution.Path != PathDiscovery {
				t.Errorf("Path = %q, want %q", res.Resolution.Path, PathDiscovery)
			}
			if res.Resolution.LookupReason != tc.reason {
				t.Errorf("LookupReason = %q, want %q", res.Resolution.LookupReason, tc.reason)
			}
		})
	}
}

func TestPayInconclusiveLookupWithoutPinsIsNotDetermined(t *testing.T) {
	cases := []struct {
		name       string
		resp       stubResponse
		reason     LookupReason
		candidates []string
		message    string
	}{
		{"no operator", stubResponse{200, lookupEmptyBody}, LookupNoOperator, nil, "found no operator"},
		{"several operators", stubResponse{200, twoOperatorLookup}, LookupSeveralOperators, []string{"OPA", "OPB"}, "returned 2 operators (OPA, OPB)"},
		{"nearest match", stubResponse{200, lookupNearestBody}, LookupNearestMatch, nil, "nearest match"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := newPayAPI()
			api.products = threeOperatorCatalogue()
			resp := tc.resp
			api.lookupResp = &resp

			_, err := api.client(t).Pay(context.Background(), noPins())
			re, ok := IsResolutionError(err)
			if !ok || re.Reason != ReasonOperatorNotDetermined {
				t.Fatalf("err = %v, want ReasonOperatorNotDetermined", err)
			}
			var inc *InconclusiveLookupError
			if !errors.As(err, &inc) {
				t.Fatalf("err = %v, want it to wrap an *InconclusiveLookupError", err)
			}
			if inc.Reason != tc.reason || !eqStrings(inc.Candidates, tc.candidates) {
				t.Errorf("inconclusive = %+v, want Reason %q Candidates %v", inc, tc.reason, tc.candidates)
			}
			if re.Resolution.LookupReason != tc.reason {
				t.Errorf("Resolution.LookupReason = %q, want %q", re.Resolution.LookupReason, tc.reason)
			}
			if !strings.Contains(err.Error(), tc.message) {
				t.Errorf("message %q does not name the cause (%q)", err.Error(), tc.message)
			}
			if len(api.sends) != 0 {
				t.Errorf("sent %v, want nothing", api.sentSkus())
			}
		})
	}
}

// TestDetectOperator maps every lookup shape seen on the live API, plus the
// errors, to an operator or an error -- never neither.
func TestDetectOperator(t *testing.T) {
	cases := []struct {
		name     string
		resp     stubResponse
		operator string
		reason   LookupReason // inconclusive reason; "" when not inconclusive
		code     string       // DingConnect code of a real failure
	}{
		{"one item", stubResponse{200, lookupBody("OPA")}, "OPA", "", ""},
		{"empty items (junk input, or an account serving nothing)", stubResponse{200, lookupEmptyBody}, "", LookupNoOperator, ""},
		{"several items", stubResponse{200, twoOperatorLookup}, "", LookupSeveralOperators, ""},
		{"nearest match", stubResponse{200, lookupNearestBody}, "", LookupNearestMatch, ""},
		{"empty account number", stubResponse{400, lookupParamMissing}, "", "", CodeParameterMissing},
		{"bad key", stubResponse{401, lookupAuthFailedBody}, "", "", CodeAuthenticationFailed},
		{"rate limited", stubResponse{200, lookupRateLimitBody}, "", "", CodeRateLimited},
		// AccountNumberInvalid is a SendTransfer code; if the lookup ever
		// returns it, it is a real answer about the number, not an
		// invitation to try several operators.
		{"account number invalid", stubResponse{200, `{"Items":[],"ResultCode":4,"ErrorCodes":[{"Code":"AccountNumberInvalid"}]}`}, "", "", CodeAccountNumberInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := newPayAPI()
			resp := tc.resp
			api.lookupResp = &resp

			op, _, err := api.client(t).detectOperator(context.Background(), "5491112345678")
			if op != tc.operator {
				t.Errorf("operator = %q, want %q", op, tc.operator)
			}
			if (op == "") == (err == nil) {
				t.Fatalf("operator %q with err %v: want exactly one of them", op, err)
			}
			var inc *InconclusiveLookupError
			isInc := errors.As(err, &inc)
			switch {
			case tc.reason != "":
				if !isInc || inc.Reason != tc.reason {
					t.Errorf("err = %v, want inconclusive %q", err, tc.reason)
				}
			case tc.code != "":
				if isInc || !HasCode(err, tc.code) {
					t.Errorf("err = %v, want a real failure carrying %s", err, tc.code)
				}
			}
		})
	}
}

func ptr[T any](v T) *T { return &v }

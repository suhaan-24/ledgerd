package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// FuzzDecodeTransferRequest: the strict decoder never panics, only returns
// requestError values, and anything it accepts is valid JSON with no
// duplicate keys that encoding/json decodes to the same struct.
func FuzzDecodeTransferRequest(f *testing.F) {
	for _, s := range []string{
		`{"from_account_id":"a","to_account_id":"b","amount":1}`,
		`{"amount":1,"amount":2}`, `{"Amount":1,"amount":2}`, `{"x":1}`, `[]`, `null`, ``, `{`,
		`{"amount":{"a":{"b":[1,2,{"c":1,"c":2}]}}}`, `{"amount":1}{}`, `"str"`, `{"amount":1e400}`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		r := httptest.NewRequest(http.MethodPost, "/v1/transfers", bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		var got transferRequest
		err := decodeJSON(r, &got, false)
		if err != nil {
			var reqErr *requestError
			if !errors.As(err, &reqErr) || reqErr.status < 400 || reqErr.status > 499 {
				t.Fatalf("non-request error %T %v", err, err)
			}
			return
		}
		if !json.Valid(body) {
			t.Fatalf("accepted invalid JSON %q", body)
		}
		if checkDuplicateKeys(body) != nil {
			t.Fatalf("accepted duplicate keys %q", body)
		}
		var want transferRequest
		if err := json.Unmarshal(body, &want); err != nil {
			t.Fatalf("accepted body that encoding/json rejects: %q: %v", body, err)
		}
		if want.FromAccountID != got.FromAccountID || want.ToAccountID != got.ToAccountID || !bytes.Equal(want.Amount, got.Amount) {
			t.Fatalf("decoded differently: %+v vs %+v", got, want)
		}
	})
}

func TestDuplicateKeysFoldLikeEncodingJSON(t *testing.T) {
	t.Parallel()
	dups := []string{
		`{"amount":1,"amount":2}`,
		`{"amount":1,"AMOUNT":2}`,
		`{"password":"a","pa\u017fsword":"b"}`, // U+017F long s folds to s
		`{"password":"a","paſsword":"b"}`,
		`{"key":1,"\u212aey":2}`, // U+212A Kelvin sign folds to k
		`{"a":{"x":1,"X":2}}`,
	}
	for _, body := range dups {
		if err := checkDuplicateKeys([]byte(body)); err == nil {
			t.Errorf("%s: duplicate not detected", body)
		}
	}
	for _, body := range []string{`{"a":1,"b":2}`, `{"ss":1,"ß":2}`, `{"a":{"x":1},"b":{"x":1}}`} {
		if err := checkDuplicateKeys([]byte(body)); err != nil {
			t.Errorf("%s: false positive %v", body, err)
		}
	}
	// The property that matters: every folded pair really does collide in
	// encoding/json, i.e. it would silently pick one of the two values.
	var got struct{ Password string }
	_ = json.Unmarshal([]byte(`{"password":"a","paſsword":"b"}`), &got)
	if got.Password != "b" {
		t.Fatalf("expected encoding/json to treat paſsword as password, got %q", got.Password)
	}
}

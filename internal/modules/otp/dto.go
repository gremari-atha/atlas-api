package otp

import "encoding/json"

type CreateRequest struct {
	URI       string  `json:"uri"`
	Secret    string  `json:"secret"`
	Issuer    *string `json:"issuer"`
	Label     *string `json:"label"`
	Type      *string `json:"otp_type"`
	Algorithm *string `json:"algorithm"`
	Digits    *int    `json:"digits"`
	Period    *int    `json:"period"`
	Counter   *uint64 `json:"counter"`
	AccountID *int64  `json:"account_id,string"`
}
type PreviewRequest struct {
	URI string `json:"uri"`
}
type ImportRequest struct {
	Payloads     []string `json:"payloads"`
	CandidateIDs []string `json:"candidate_ids"`
}
type ExportRequest struct {
	OTPIDs []int64 `json:"otp_ids"`
	Format string  `json:"format"`
}

type Optional[T any] struct {
	Set, Null bool
	Value     T
}

func (o *Optional[T]) UnmarshalJSON(b []byte) error {
	o.Set = true
	if string(b) == "null" {
		o.Null = true
		return nil
	}
	return json.Unmarshal(b, &o.Value)
}

type UpdateRequest struct {
	AccountID Optional[int64]  `json:"account_id"`
	Issuer    Optional[string] `json:"issuer"`
	Label     Optional[string] `json:"label"`
	Algorithm Optional[string] `json:"algorithm"`
	Digits    Optional[int]    `json:"digits"`
	Period    Optional[int]    `json:"period"`
	Counter   Optional[uint64] `json:"counter"`
	Secret    Optional[string] `json:"secret"`
}

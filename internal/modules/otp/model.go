package otp

import "time"

const pageLimit = 10

type Credential struct {
	Issuer    string  `json:"issuer"`
	Label     string  `json:"label"`
	Type      string  `json:"otp_type"`
	Algorithm string  `json:"algorithm"`
	Digits    int     `json:"digits"`
	Period    *int    `json:"period"`
	Counter   *uint64 `json:"counter"`
	Secret    string  `json:"-"`
}

type AccountInfo struct {
	ID          int64  `json:"id,string"`
	Label       string `json:"label"`
	Email       string `json:"email"`
	ProductName string `json:"product_name"`
	VariantName string `json:"variant_name"`
}

type Record struct {
	ID        int64        `json:"id,string"`
	AccountID *int64       `json:"account_id,string,omitempty"`
	Account   *AccountInfo `json:"account,omitempty"`
	Credential
	Source          *string    `json:"source,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
	CurrentCode     string     `json:"current_code"`
	NextCode        string     `json:"next_code,omitempty"`
	WindowStart     *time.Time `json:"window_start,omitempty"`
	ExpiresAt       *time.Time `json:"expires_at,omitempty"`
	ConsumedCounter *uint64    `json:"consumed_counter,omitempty"`
	NextCounter     *uint64    `json:"next_counter,omitempty"`
}

type Page struct {
	Data       []Record  `json:"data"`
	Meta       PageMeta  `json:"meta"`
	ServerTime time.Time `json:"server_time"`
}

type PageMeta struct {
	Total      int64 `json:"total"`
	Page       int   `json:"page"`
	Limit      int   `json:"limit"`
	TotalPages int   `json:"totalPages"`
}

type Candidate struct {
	CandidateID string `json:"candidate_id"`
	Credential
	Status     string  `json:"status"`
	Duplicate  bool    `json:"duplicate"`
	Error      *string `json:"error"`
	source     string
	occurrence int
}

type domainError struct {
	status  int
	message string
}

func (e *domainError) Error() string             { return e.message }
func errDomain(status int, message string) error { return &domainError{status, message} }

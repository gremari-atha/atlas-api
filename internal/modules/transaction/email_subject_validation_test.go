package transaction

import "testing"

func TestValidateEmailSubjectEventContext(t *testing.T) {
	valid := "netflixOtp"
	invalid := "netflix otp"

	for _, method := range []string{"RAW", "OTP_EXTRACT", "NETFLIX_URL_EXTRACT", "CLAUDE_MAGIC_LINK", " otp_extract "} {
		if err := validateEmailSubjectEventContext(&valid, method); err != nil {
			t.Errorf("valid context rejected for %q: %v", method, err)
		}
		if err := validateEmailSubjectEventContext(nil, method); err == nil {
			t.Errorf("nil context accepted for %q", method)
		}
		if err := validateEmailSubjectEventContext(&invalid, method); err == nil {
			t.Errorf("invalid context accepted for %q", method)
		}
	}
}

func TestValidateEmailSubjectEventContextDoesNotGuessUnknownMethods(t *testing.T) {
	if err := validateEmailSubjectEventContext(nil, "UNKNOWN_OTP_EXTRACT"); err != nil {
		t.Fatalf("unknown non-producing method was treated as a known event producer: %v", err)
	}
}

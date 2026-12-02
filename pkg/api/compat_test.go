package api

import "testing"

// The protocol values of 1.0 (docs/compatibility.md, D-108): clients
// compare these strings and numbers, so each keeps its value in every 1.x.
func TestCompatProtocolValues(t *testing.T) {
	if Version != 1 {
		t.Errorf("protocol version %d", Version)
	}
	values := [][2]string{
		{string(CodeBadRequest), "bad_request"},
		{string(CodeUnsupportedVersion), "unsupported_version"},
		{string(CodeUnknownCommand), "unknown_command"},
		{string(CodePermissionDenied), "permission_denied"},
		{string(CodeUnavailable), "unavailable"},
		{string(CodeUnsupported), "unsupported"},
		{string(CodeInvalidConfig), "invalid_configuration"},
		{string(CodeConflict), "conflict"},
		{string(CodeInternal), "internal"},
		{string(TierRead), "read"},
		{string(TierOperate), "operate"},
		{string(TierAdmin), "admin"},
		{string(LogSourceJournal), "journal"},
		{string(LogSourceFile), "file"},
	}
	for _, v := range values {
		if got, want := v[0], v[1]; got != want {
			t.Errorf("%q is now %q", want, got)
		}
	}
}

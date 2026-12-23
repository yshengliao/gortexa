package signature

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/yshengliao/gortexa/httpmw/internal/command"
)

// Binding identifies the application's signing contract and the resources
// covered by it. Select Profile from route configuration, not a client hint.
// KeyVersion is mandatory. An empty Subject or Resource still occupies a line.
type Binding struct {
	Profile, KeyVersion, Subject, Resource string
}

// BoundMessage builds bytes for an application verifier. It does not sign,
// authenticate, check freshness or consume a nonce. New and NewV2 do not accept
// this format. Require the returned principal to own the selected key and
// verify the MAC before consuming the nonce or trusting any field.
//
// The first five LF-separated lines are gortexa-bound-v1, profile, key
// version, subject and resource. The remaining lines follow Gortexa v2,
// including its version line. X-Timestamp must contain canonical Unix seconds
// or UTC RFC3339Nano. The original representation is covered by the MAC.
func BoundMessage(r *http.Request, b Binding, maxBodyBytes int64) ([]byte, Principal, time.Time, error) {
	if r == nil || !token(b.Profile) || !token(b.KeyVersion) || b.Subject != "" && !token(b.Subject) || b.Resource != "" && !token(b.Resource) {
		return nil, Principal{}, time.Time{}, command.ErrInput
	}
	p, stamp, idem, ok := fields(r)
	nonce, valid := readNonce(r.Header)
	if !ok || !valid {
		return nil, Principal{}, time.Time{}, command.ErrInput
	}
	var at time.Time
	if sec, err := strconv.ParseInt(stamp, 10, 64); err == nil {
		if sec < 0 || sec > 253402300799 || strconv.FormatInt(sec, 10) != stamp {
			return nil, Principal{}, time.Time{}, command.ErrInput
		}
		at = time.Unix(sec, 0).UTC()
	} else {
		parsed, err := time.Parse(time.RFC3339Nano, stamp)
		if err != nil || parsed.Unix() < 0 || parsed.UTC().Format(time.RFC3339Nano) != stamp {
			return nil, Principal{}, time.Time{}, command.ErrInput
		}
		at = parsed.UTC()
	}
	data, err := canonical(r, p, stamp, idem, nonce, maxBodyBytes)
	if err != nil {
		return nil, Principal{}, time.Time{}, err
	}
	prefix := strings.Join([]string{"gortexa-bound-v1", b.Profile, b.KeyVersion, b.Subject, b.Resource, ""}, "\n")
	return append([]byte(prefix), data...), p, at, nil
}

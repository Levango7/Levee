package metrics

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestTLSCertExpiryGaugeRendersUnixSeconds(t *testing.T) {
	m := New()
	notAfter := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	m.SetTLSCertExpiry(notAfter)

	var b strings.Builder
	m.render(&b)
	rendered := b.String()

	assert.Contains(t, rendered,
		"# TYPE levee_tls_cert_expiry_timestamp_seconds gauge")
	assert.Contains(t, rendered,
		"levee_tls_cert_expiry_timestamp_seconds 1798859045")
	assert.Equal(t, notAfter.Unix(), m.TLSCertExpiry())
}

func TestTLSCertExpiryGaugeZeroMeansNoCertificate(t *testing.T) {
	m := New()
	assert.Equal(t, int64(0), m.TLSCertExpiry())
}

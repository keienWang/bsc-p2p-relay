// SPDX-License-Identifier: GPL-3.0-or-later
package relay

import "testing"

func BenchmarkLiteralLoopback(b *testing.B) {
	for _, host := range []string{"127.0.0.1", "::1", "::ffff:127.0.0.1"} {
		b.Run(host, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if !isLiteralLoopback(host) {
					b.Fatal("valid local host was rejected")
				}
			}
		})
	}
}

func TestLiteralLoopbackRepresentativeAddresses(t *testing.T) {
	for _, tc := range []struct {
		host string
		want bool
	}{
		{"127.0.0.1", true}, {"::1", true},
		{"127.0.0.2", true}, {"127.255.255.255", true},
		{"0:0:0:0:0:0:0:1", true}, {"::ffff:127.0.0.1", true},
		{"192.0.2.1", false}, {"2001:db8::1", false},
		{"::ffff:192.0.2.1", false}, {"localhost", false},
		{"", false},
	} {
		if got := isLiteralLoopback(tc.host); got != tc.want {
			t.Errorf("isLiteralLoopback(%q) = %t, want %t", tc.host, got, tc.want)
		}
	}
}

package adbserver

import "testing"

func TestConnectFailureNamesTheCause(t *testing.T) {
	for _, tc := range []struct{ out, want string }{
		{"failed to connect to '192.168.1.225:39353': No route to host", rejectNoRoute},
		{"failed to connect to '192.168.1.225:39353': Connection refused", rejectConnectFail},
		{"failed to authenticate to 192.168.1.225:39353", rejectConnectFail},
		{"connected to 192.168.1.225:39353", rejectUnproven},
		{"", rejectUnproven},
	} {
		if got := connectFailure(tc.out); got != tc.want {
			t.Errorf("connectFailure(%q) = %q, want %q", tc.out, got, tc.want)
		}
	}
}

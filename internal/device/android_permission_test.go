// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0
package device

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

func TestGrantAndroidPermission(t *testing.T) {
	// pm's output for each case, as captured on lab devices (2026-12-05).
	cases := []struct {
		name    string
		stdout  string
		err     error
		unknown bool
		ok      bool
	}{
		{name: "granted (Android 17)", ok: true},
		{
			name:    "undefined (Android 14)",
			stdout:  "\nException occurred while executing 'grant':\njava.lang.IllegalArgumentException: Unknown permission: android.permission.ACCESS_LOCAL_NETWORK\n",
			err:     errors.New("exit status 255"),
			unknown: true,
		},
		{
			name:    "undefined (Android 16)",
			stdout:  "\nException occurred while executing 'grant':\njava.lang.IllegalArgumentException: Unknown permission android.permission.ACCESS_LOCAL_NETWORK\n\tat com.android.server...\n",
			err:     errors.New("exit status 255"),
			unknown: true,
		},
		{
			name:   "not declared by the package",
			stdout: "\nException occurred while executing 'grant':\njava.lang.SecurityException: Package com.spyder.player has not requested permission android.permission.ACCESS_LOCAL_NETWORK\n",
			err:    errors.New("exit status 255"),
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			old := androidAdb
			t.Cleanup(func() { androidAdb = old })
			var got []string
			androidAdb = func(ctx context.Context, args ...string) ([]byte, []byte, error) {
				got = append([]string(nil), args...)
				return []byte(c.stdout), nil, c.err
			}
			err := GrantAndroidPermission(context.Background(), "SERIAL", "com.spyder.player", AndroidLocalNetworkPermission)
			want := []string{"-s", "SERIAL", "shell", "pm", "grant", "com.spyder.player", "android.permission.ACCESS_LOCAL_NETWORK"}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("adb args = %v, want %v", got, want)
			}
			switch {
			case c.ok && err != nil:
				t.Fatalf("err = %v, want nil", err)
			case c.unknown && !errors.Is(err, ErrAndroidPermissionUnknown):
				t.Fatalf("err = %v, want ErrAndroidPermissionUnknown", err)
			case !c.ok && !c.unknown && (err == nil || errors.Is(err, ErrAndroidPermissionUnknown)):
				t.Fatalf("err = %v, want a plain failure", err)
			}
		})
	}
}

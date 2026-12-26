// SPDX-License-Identifier: AGPL-3.0-or-later

package bridge

import (
	"errors"
	"testing"

	"homewren-bridges/discord/discordapi"
	"homewren-bridges/discord/hfcp"
)

func TestSnowflake(t *testing.T) {
	for in, want := range map[string]string{
		"80351110224678912":        "80351110224678912",
		" 80351110224678912 ":      "80351110224678912",
		"<#80351110224678912>":     "80351110224678912",
		"<@80351110224678912>":     "80351110224678912",
		"<@!80351110224678912>":    "80351110224678912",
		"1234":                     "",
		"general":                  "",
		"8035111022467891a":        "",
		"803511102246789123456789": "",
	} {
		got, ok := snowflake(in)
		if got != want || ok != (want != "") {
			t.Errorf("snowflake(%q) = %q %v", in, got, ok)
		}
	}
}

func TestOpenError(t *testing.T) {
	for _, c := range []struct {
		err  error
		code string
	}{
		{&discordapi.Error{Status: 404, Code: 10003}, "bridge.not_found"},
		{&discordapi.Error{Status: 403, Code: 50007}, "bridge.not_allowed"},
		{&discordapi.Error{Status: 503}, "bridge.unreachable"},
		{&discordapi.Error{Status: 401}, "bridge.unreachable"},
		{errors.New("dial tcp: connection refused"), "bridge.unreachable"},
		{&hfcp.Error{Status: 403, Code: "reach.denied"}, "reach.denied"},
		{&hfcp.Error{Status: 403, Code: "bridge.act_as"}, "bridge.not_allowed"},
		{errNotText, "bridge.not_allowed"},
	} {
		if got := openError(c.err); got.Code != c.code || got.Message == "" {
			t.Errorf("openError(%v) = %+v, want %s", c.err, got, c.code)
		}
	}
}

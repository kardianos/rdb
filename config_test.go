// Copyright 2014 Daniel Theophanes.
// Use of this source code is governed by a zlib-style
// license that can be found in the LICENSE file.

package rdb

import (
	"bytes"
	"encoding/json"
	"testing"
)

var configTestPass = map[string]*Config{
	"driver://username:password@localUrl:1234/ServerInstance?db=mydatabase&opt_1=valA&opt_2=valB": {
		DriverName: "driver",
		Username:   "username",
		Password:   "password",
		Hostname:   "localUrl",
		Port:       1234,
		Instance:   "ServerInstance",
		Database:   "mydatabase",
		KV: map[string]interface{}{
			"1": "valA",
			"2": "valB",
		},
	},
	"driver://username:password@localUrl:1234?db=mydatabase": {
		DriverName: "driver",
		Username:   "username",
		Password:   "password",
		Hostname:   "localUrl",
		Port:       1234,
		Instance:   "",
		Database:   "mydatabase",
		KV:         make(map[string]interface{}),
	},
	"driver://username@localUrl?db=mydatabase": {
		DriverName: "driver",
		Username:   "username",
		Password:   "",
		Hostname:   "localUrl",
		Port:       0,
		Instance:   "",
		Database:   "mydatabase",
		KV:         make(map[string]interface{}),
	},
	"driver://localUrl?db=mydatabase": {
		DriverName: "driver",
		Username:   "",
		Password:   "",
		Hostname:   "localUrl",
		Port:       0,
		Instance:   "",
		Database:   "mydatabase",
		KV:         make(map[string]interface{}),
	},
	"sqlite:///C:/folder/file.sqlite3?opt_1=valA&opt_2=valB": {
		DriverName: "sqlite",
		Username:   "",
		Password:   "",
		Hostname:   "",
		Port:       0,
		Instance:   "C:/folder/file.sqlite3",
		Database:   "",
		KV: map[string]interface{}{
			"1": "valA",
			"2": "valB",
		},
	},
	"driver://localUrl/EVOLUTION?db=MatchX&column_key=8xMmOS3TniY.D_nkUzXfPex74GSfdB5uqHDp1J0W_kvnQ3ziJIn0jq0&column_key=AAAAAAAAAAA.BBBB": {
		DriverName: "driver",
		Hostname:   "localUrl",
		Instance:   "EVOLUTION",
		Database:   "MatchX",
		ColumnKeys: []string{"8xMmOS3TniY.D_nkUzXfPex74GSfdB5uqHDp1J0W_kvnQ3ziJIn0jq0", "AAAAAAAAAAA.BBBB"},
		KV:         make(map[string]interface{}),
	},
	"driver://localUrl?db=mydatabase&packet_size=32767": {
		DriverName: "driver",
		Hostname:   "localUrl",
		Database:   "mydatabase",
		PacketSize: 32767,
		KV:         make(map[string]interface{}),
	},
	"sqlite:///srv/folder/file.sqlite3": {
		DriverName: "sqlite",
		Username:   "",
		Password:   "",
		Hostname:   "",
		Port:       0,
		Instance:   "srv/folder/file.sqlite3",
		Database:   "",
		KV:         make(map[string]interface{}),
	},
}

func TestConfigURL(t *testing.T) {
	for url, confExpect := range configTestPass {
		conf, err := ParseConfigURL(url)
		if err != nil {
			if _, is := err.(DriverNotFound); !is {
				t.Fatalf("Invalid connection string: %v", err)
			}
		}
		got, _ := json.MarshalIndent(conf, "", "\t")
		want, _ := json.MarshalIndent(confExpect, "", "\t")
		if !bytes.Equal(got, want) {
			t.Errorf("Not as expected:\nurl: %s\ngot: %s\nwant: %s", url, got, want)
		}
	}
}

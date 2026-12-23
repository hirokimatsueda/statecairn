package statestore

import (
	"bytes"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
)

// A State as terraform writes it (format version 4), with a "serial" key
// nested in a resource's attributes that must not change.
const sampleState = `{
  "version": 4,
  "terraform_version": "1.17.1",
  "serial": 7,
  "lineage": "3f2b9c1e-0000-4000-8000-000000000000",
  "outputs": {
    "name": {
      "value": "example",
      "type": "string"
    }
  },
  "resources": [
    {
      "mode": "managed",
      "type": "terraform_data",
      "name": "x",
      "provider": "provider[\"terraform.io/builtin/terraform\"]",
      "instances": [
        {
          "schema_version": 0,
          "attributes": {
            "id": "a",
            "input": {"value": {"serial": 7}, "type": ["object", {"serial": "number"}]}
          }
        }
      ]
    }
  ],
  "check_results": null
}
`

func TestSetSerial(t *testing.T) {
	out, err := SetSerial([]byte(sampleState), 12)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(sampleState, `"serial": 7,`, `"serial": 12,`, 1)
	if string(out) != want {
		t.Errorf("got\n%s\nwant\n%s", out, want)
	}
	var head struct {
		Serial  int64  `json:"serial"`
		Lineage string `json:"lineage"`
	}
	if err := json.Unmarshal(out, &head); err != nil || head.Serial != 12 || head.Lineage != "3f2b9c1e-0000-4000-8000-000000000000" {
		t.Errorf("read back %+v, %v", head, err)
	}
}

func TestSetSerialKeepsLayout(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{`{"version":4,"serial":0}`, `{"version":4,"serial":123}`},
		{`{"serial":99999,"version":4}`, `{"serial":123,"version":4}`},
		{"{ \"version\" : 4 ,\n\t\"serial\"\t:\r\n 5 , \"x\": [1, {\"serial\": 5}] }\n", "{ \"version\" : 4 ,\n\t\"serial\"\t:\r\n 123 , \"x\": [1, {\"serial\": 5}] }\n"},
		{`{"version":4,"lineage":"serial","serial":1}`, `{"version":4,"lineage":"serial","serial":123}`},
		{`{"version":4,"s\u0065rial":1,"other":"x"}`, `{"version":4,"s\u0065rial":123,"other":"x"}`},
	} {
		out, err := SetSerial([]byte(tc.in), 123)
		if err != nil {
			t.Errorf("%q: %v", tc.in, err)
			continue
		}
		if string(out) != tc.want {
			t.Errorf("%q: got %q, want %q", tc.in, out, tc.want)
		}
	}
}

func TestSetSerialRefuses(t *testing.T) {
	for _, in := range []string{
		``,
		`[]`,
		`"x"`,
		`{"version":4}`,                        // no serial
		`{"serial":1}`,                         // no version
		`{"version":3,"serial":1}`,             // older format
		`{"version":"4","serial":1}`,           // version as a string
		`{"version":4.0,"serial":1}`,           // not the integer 4
		`{"version":4,"version":4,"serial":1}`, // duplicate version
		`{"version":4,"serial":1,"serial":2}`,  // duplicate serial
		`{"version":4,"serial":-1}`,
		`{"version":4,"serial":1.5}`,
		`{"version":4,"serial":1e3}`,
		`{"version":4,"serial":"1"}`,
		`{"version":4,"serial":01}`,
		`{"version":4,"serial":null}`,
		`{"version":4,"serial":18446744073709551616}`, // beyond uint64
		`{"version":4,"serial":1`,                     // truncated
		`{"version":4,"serial":1}{}`,                  // trailing document
		`{"version":4,"serial":1} x`,
		`{"version":4,"serial":1,"x":[1,}`, // broken elsewhere
	} {
		if out, err := SetSerial([]byte(in), 2); !errors.Is(err, ErrStateFormat) {
			t.Errorf("%q: got %q, %v", in, out, err)
		}
	}
	for _, serial := range []int64{-1, MaxSerial} {
		if _, err := SetSerial([]byte(`{"version":4,"serial":1}`), serial); err == nil {
			t.Errorf("serial %d accepted", serial)
		}
	}
	if _, err := SetSerial([]byte(`{"version":4,"serial":1}`), MaxSerial-1); err != nil {
		t.Errorf("largest serial: %v", err)
	}
}

// FuzzSetSerial checks that whatever SetSerial accepts, it changes only the
// digits of the top-level serial.
func FuzzSetSerial(f *testing.F) {
	f.Add([]byte(sampleState), int64(8))
	f.Add([]byte(`{"version":4,"serial":0}`), int64(1))
	f.Add([]byte(`{"serial" : 3 , "version":4 , "a":{"serial":3}}`), int64(4))
	f.Fuzz(func(t *testing.T, in []byte, serial int64) {
		out, err := SetSerial(in, serial)
		if err != nil {
			return
		}
		var head struct {
			Serial *int64 `json:"serial"`
		}
		if err := json.Unmarshal(out, &head); err != nil || head.Serial == nil || *head.Serial != serial {
			t.Fatalf("read back %v from %q", err, out)
		}
		// out and in differ only in one run of digits on each side.
		i := 0
		for i < len(in) && i < len(out) && in[i] == out[i] {
			i++
		}
		j := 0
		for j < len(in)-i && j < len(out)-i && in[len(in)-1-j] == out[len(out)-1-j] {
			j++
		}
		for _, part := range [][]byte{in[i : len(in)-j], out[i : len(out)-j]} {
			if bytes.ContainsFunc(part, func(r rune) bool { return r < '0' || r > '9' }) {
				t.Fatalf("changed %q in %q to %q", in[i:len(in)-j], in, out)
			}
		}
		if !strings.Contains(string(out), strconv.FormatInt(serial, 10)) {
			t.Fatalf("%q does not hold %d", out, serial)
		}
	})
}

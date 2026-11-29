package openapi

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"

	jsoniter "github.com/json-iterator/go"
)

func TestDocumentVersions(t *testing.T) {
	factories := map[string]func(bool) Schema{
		"boolean": func(nullable bool) Schema { return &Boolean{Nullable: nullable} },
		"integer": func(nullable bool) Schema { return &Integer[int]{Nullable: nullable} },
		"number":  func(nullable bool) Schema { return &Number[float64]{Nullable: nullable} },
		"string":  func(nullable bool) Schema { return &String{Nullable: nullable} },
		"array": func(nullable bool) Schema {
			return &Array{Nullable: nullable, Items: &String{Nullable: true}}
		},
		"object": func(nullable bool) Schema { return &Object{Nullable: nullable} },
	}

	// Reuse the same schemas across versions to check that encoding does not mutate them.
	payload := &Object{}
	for typ, factory := range factories {
		payload.Properties = append(payload.Properties,
			ObjectProperty{Name: typ, Schema: factory(false)},
			ObjectProperty{Name: typ + "Nullable", Schema: factory(true)},
		)
	}

	for _, tc := range []struct {
		name          string
		version       string
		selectVersion string
	}{
		{"default", "3.0.0", ""},
		{"opt-in", "3.1.0", "3.1"},
		{"explicit-3.0", "3.0.0", "3.0"},
		{"default-after-opt-in", "3.0.0", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := NewDocument(Info{Title: "Test API", Version: "1.0.0"})
			if tc.selectVersion != "" {
				if err := doc.SetVersion(tc.selectVersion); err != nil {
					t.Fatal(err)
				}
			}
			if err := doc.paths.AddOperation("/test", &Operation{
				Id:       "test",
				Method:   "GET",
				Response: &Ref{Name: "Payload", Schema: payload},
			}); err != nil {
				t.Fatal(err)
			}

			var buf bytes.Buffer
			stream := jsoniter.NewStream(jsoniter.ConfigDefault, &buf, 512)
			if err := doc.JsonEncode(stream); err != nil {
				t.Fatal(err)
			}
			if err := stream.Flush(); err != nil {
				t.Fatal(err)
			}

			var output struct {
				Version    string `json:"openapi"`
				Components struct {
					Schemas map[string]struct {
						Properties map[string]map[string]any
					}
				}
			}
			if err := json.Unmarshal(buf.Bytes(), &output); err != nil {
				t.Fatal(err)
			}
			if output.Version != tc.version {
				t.Fatalf("version = %q, want %q", output.Version, tc.version)
			}

			checkType := func(schema map[string]any, typ string, nullable bool) {
				t.Helper()
				var wantType any = typ
				if nullable && tc.version == "3.1.0" {
					wantType = []any{typ, "null"}
				}
				if !reflect.DeepEqual(schema["type"], wantType) {
					t.Errorf("type = %v, want %v", schema["type"], wantType)
				}
				value, exists := schema["nullable"]
				wantNullable := nullable && tc.version == "3.0.0"
				if exists != wantNullable || exists && value != true {
					t.Errorf("nullable = %v (present: %v), want present: %v", value, exists, wantNullable)
				}
			}

			properties := output.Components.Schemas["Payload"].Properties
			for typ := range factories {
				checkType(properties[typ], typ, false)
				checkType(properties[typ+"Nullable"], typ, true)
			}
			checkType(properties["array"]["items"].(map[string]any), "string", true)
		})
	}
}

func TestDocumentSetVersion(t *testing.T) {
	doc := NewDocument(Info{})
	for _, version := range []string{"", "3.2", "invalid"} {
		if err := doc.SetVersion(version); err == nil {
			t.Errorf("SetVersion(%q) succeeded", version)
		}
		if doc.version != version30 {
			t.Fatal("unsupported version changed the default")
		}
	}
	for _, version := range []string{"3.1", "3.0", "3.1"} {
		if err := doc.SetVersion(version); err != nil {
			t.Fatal(err)
		}
		if doc.version != version+".0" {
			t.Fatalf("version = %q after SetVersion(%q)", doc.version, version)
		}
		if err := doc.SetVersion("3.2"); err == nil {
			t.Fatal("unsupported version succeeded")
		}
		if doc.version != version+".0" {
			t.Fatal("unsupported version changed the selection")
		}
	}
}

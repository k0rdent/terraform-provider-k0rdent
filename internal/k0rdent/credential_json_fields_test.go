package k0rdent

import (
	"encoding/json"
	"reflect"
	"testing"
)

// The hand-written encoders in templates/added/credential-json.tmpl list their
// fields by hand, so a field the spec adds later would be dropped silently.
// This test fills every exported field and requires each encoder to send the
// same JSON as the plain struct with the same fields and tags.
func TestCredentialEncodersSendEveryField(t *testing.T) {
	for _, v := range []any{
		ApiKeyGrant{},
		ClientCredentialsGrant{},
		RefreshTokenGrant{},
		CreateWebhookSubscriptionJSONRequestBody{},
		RotateWebhookSubscriptionSecretJSONRequestBody{},
	} {
		typ := reflect.TypeOf(v)
		t.Run(typ.Name(), func(t *testing.T) {
			assertCredentialEncoder(t, typ)
		})
	}
}

func assertCredentialEncoder(t *testing.T, typ reflect.Type) {
	t.Helper()
	filled := reflect.New(typ).Elem()
	setSample(filled, 1)

	got, err := json.Marshal(filled.Interface())
	if err != nil {
		t.Fatalf("encoder: %v", err)
	}
	want, err := json.Marshal(plainCopy(filled).Interface())
	if err != nil {
		t.Fatalf("plain struct: %v", err)
	}
	var gotMap, wantMap map[string]any
	if err := json.Unmarshal(got, &gotMap); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(want, &wantMap); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotMap, wantMap) {
		t.Fatalf("encoder sends %s, the struct's fields are %s: add the new field to templates/added/credential-json.tmpl", got, want)
	}
}

// plainCopy returns v as an unnamed struct with the same fields and tags and
// no methods, so encoding/json encodes it field by field.
func plainCopy(v reflect.Value) reflect.Value {
	fields := make([]reflect.StructField, 0, v.NumField())
	for i := range v.NumField() {
		if f := v.Type().Field(i); f.IsExported() {
			fields = append(fields, reflect.StructField{Name: f.Name, Type: f.Type, Tag: f.Tag})
		}
	}
	out := reflect.New(reflect.StructOf(fields)).Elem()
	for _, f := range fields {
		out.FieldByName(f.Name).Set(v.FieldByName(f.Name))
	}
	return out
}

package proto

import (
	"bytes"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"
	pb "google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

func TestGetSubRsp_SpecsJson_DescriptorAndRoundtrip(t *testing.T) {
	desc := (&GetSubRsp{}).ProtoReflect().Descriptor()
	f := desc.Fields().ByName("specs_json")
	if f == nil {
		t.Fatal("expected specs_json field on GetSubRsp descriptor")
	}
	if f.Number() != 5 {
		t.Fatalf("specs_json field number = %d, want 5", f.Number())
	}
	if f.Cardinality() != protoreflect.Repeated {
		t.Fatalf("specs_json cardinality = %v, want Repeated", f.Cardinality())
	}
	if f.Kind() != protoreflect.BytesKind {
		t.Fatalf("specs_json kind = %v, want BytesKind", f.Kind())
	}
	if f.JSONName() != "specsJson" {
		t.Fatalf("specs_json json_name = %q, want specsJson", f.JSONName())
	}

	// Ensure Batch 1 GetCertsRsp.msg remains intact as well.
	certsDesc := (&GetCertsRsp{}).ProtoReflect().Descriptor()
	msgField := certsDesc.Fields().ByName("msg")
	if msgField == nil || msgField.Number() != 3 {
		t.Fatalf("expected GetCertsRsp.msg field #3 intact, got %v", msgField)
	}

	spec1 := []byte(`{"protocol":"vmess","host":"1.2.3.4","port":443,"extensions":{"security":"reality"}}`)
	spec2 := []byte(`{"protocol":"hysteria2","host":"2.3.4.5","port":8443,"extensions":{"up":"50 Mbps"}}`)
	in := &GetSubRsp{
		Code:      0,
		Msg:       "ok",
		Uris:      []string{"vmess://legacy", "hy2://legacy"},
		SpecsJson: [][]byte{spec1, spec2},
	}

	wire, err := pb.Marshal(in)
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}
	var out GetSubRsp
	if err := pb.Unmarshal(wire, &out); err != nil {
		t.Fatalf("proto.Unmarshal: %v", err)
	}
	if out.GetCode() != 0 || out.GetMsg() != "ok" || len(out.GetUris()) != 2 {
		t.Fatalf("proto roundtrip basic fields mismatch: %+v", &out)
	}
	if len(out.GetSpecsJson()) != 2 || !bytes.Equal(out.GetSpecsJson()[0], spec1) || !bytes.Equal(out.GetSpecsJson()[1], spec2) {
		t.Fatalf("proto roundtrip SpecsJson mismatch: %+v", out.GetSpecsJson())
	}

	jsonBytes, err := protojson.Marshal(in)
	if err != nil {
		t.Fatalf("protojson.Marshal: %v", err)
	}
	var jsonOut GetSubRsp
	if err := protojson.Unmarshal(jsonBytes, &jsonOut); err != nil {
		t.Fatalf("protojson.Unmarshal: %v", err)
	}
	if len(jsonOut.GetSpecsJson()) != 2 || !bytes.Equal(jsonOut.GetSpecsJson()[0], spec1) || !bytes.Equal(jsonOut.GetSpecsJson()[1], spec2) {
		t.Fatalf("protojson roundtrip SpecsJson mismatch: %+v", jsonOut.GetSpecsJson())
	}
}

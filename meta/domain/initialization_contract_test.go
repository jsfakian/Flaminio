package domain

import (
	"bytes"
	"testing"

	pb "github.com/flaminio/flaminio/api/gen/go/flaminio/meta/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Handwritten contract checks intentionally live outside the generated api/gen tree.
func TestInitializationProtoDescriptors(t *testing.T) {
	type field struct {
		name   string
		number protoreflect.FieldNumber
		kind   protoreflect.Kind
	}
	checks := []struct {
		message proto.Message
		fields  []field
	}{
		{&pb.CreateVolumeRequest{}, []field{{"use_profile", 9, protoreflect.EnumKind}}},
		{&pb.Volume{}, []field{{"use_profile", 9, protoreflect.EnumKind}, {"initialization", 10, protoreflect.MessageKind}}},
		{&pb.AttachRequest{}, []field{{"use_profile", 5, protoreflect.EnumKind}, {"target_nonce", 6, protoreflect.BytesKind}}},
		{&pb.AttachResponse{}, []field{{"target_handoff", 3, protoreflect.BytesKind}}},
		{&pb.InitializationState{}, []field{{"state", 1, protoreflect.EnumKind}, {"operation", 2, protoreflect.StringKind}, {"node", 3, protoreflect.StringKind}, {"epoch", 4, protoreflect.Uint64Kind}, {"first_epoch", 5, protoreflect.Uint64Kind}, {"effective_profile", 6, protoreflect.EnumKind}}},
		{&pb.PrepareVolumeUseRequest{}, []field{{"volume", 1, protoreflect.StringKind}, {"node", 2, protoreflect.StringKind}, {"first_epoch", 3, protoreflect.Uint64Kind}, {"profile", 4, protoreflect.EnumKind}}},
		{&pb.VolumeResponse{}, []field{{"volume", 1, protoreflect.MessageKind}}},
		{&pb.InitializationRequest{}, []field{{"volume", 1, protoreflect.StringKind}, {"first_epoch", 2, protoreflect.Uint64Kind}, {"operation", 3, protoreflect.StringKind}, {"node", 4, protoreflect.StringKind}, {"expected_epoch", 5, protoreflect.Uint64Kind}, {"target_nonce", 6, protoreflect.BytesKind}}},
		{&pb.InitializationResponse{}, []field{{"volume", 1, protoreflect.MessageKind}, {"operation", 2, protoreflect.StringKind}, {"epoch", 3, protoreflect.Uint64Kind}, {"credentials", 4, protoreflect.MessageKind}}},
		{&pb.InitializationCredentials{}, []field{{"replica_token", 1, protoreflect.BytesKind}, {"initializer_ticket", 2, protoreflect.BytesKind}, {"target_handoff", 3, protoreflect.BytesKind}}},
	}
	for _, check := range checks {
		md := check.message.ProtoReflect().Descriptor()
		for _, want := range check.fields {
			got := md.Fields().ByName(protoreflect.Name(want.name))
			if got == nil || got.Number() != want.number || got.Kind() != want.kind || got.Cardinality() != protoreflect.Optional {
				t.Fatalf("%s.%s descriptor %v, want tag%d/%s", md.FullName(), want.name, got, want.number, want.kind)
			}
		}
	}
	for _, check := range []struct {
		message       proto.Message
		field, target string
	}{
		{&pb.CreateVolumeRequest{}, "use_profile", "UseProfile"},
		{&pb.Volume{}, "use_profile", "UseProfile"},
		{&pb.Volume{}, "initialization", "InitializationState"},
		{&pb.AttachRequest{}, "use_profile", "UseProfile"},
		{&pb.InitializationState{}, "state", "InitializationPhase"},
		{&pb.InitializationState{}, "effective_profile", "UseProfile"},
		{&pb.PrepareVolumeUseRequest{}, "profile", "UseProfile"},
		{&pb.VolumeResponse{}, "volume", "Volume"},
		{&pb.InitializationResponse{}, "volume", "Volume"},
		{&pb.InitializationResponse{}, "credentials", "InitializationCredentials"},
	} {
		f := check.message.ProtoReflect().Descriptor().Fields().ByName(protoreflect.Name(check.field))
		var name protoreflect.Name
		if f.Kind() == protoreflect.EnumKind {
			name = f.Enum().Name()
		} else {
			name = f.Message().Name()
		}
		if string(name) != check.target {
			t.Fatalf("%T.%s type %s, want %s", check.message, check.field, name, check.target)
		}
	}
	enums := []struct {
		descriptor protoreflect.EnumDescriptor
		names      []string
	}{
		{pb.UseProfile(0).Descriptor(), []string{"USE_PROFILE_UNKNOWN", "USE_PROFILE_RAW", "USE_PROFILE_EXT4"}},
		{pb.InitializationPhase(0).Descriptor(), []string{"INITIALIZATION_PHASE_UNKNOWN", "INITIALIZATION_PHASE_SEALED_RAW", "INITIALIZATION_PHASE_FRESH_FS", "INITIALIZATION_PHASE_RESERVED", "INITIALIZATION_PHASE_STARTED", "INITIALIZATION_PHASE_READY_FS"}},
	}
	for _, enum := range enums {
		if enum.descriptor.Values().Len() != len(enum.names) {
			t.Fatalf("enum %s changed", enum.descriptor.FullName())
		}
		for n, name := range enum.names {
			v := enum.descriptor.Values().ByName(protoreflect.Name(name))
			if v == nil || v.Number() != protoreflect.EnumNumber(n) {
				t.Fatalf("enum %s %s !=%d", enum.descriptor.FullName(), name, n)
			}
		}
	}
	service := pb.File_flaminio_meta_v1_meta_proto.Services().ByName("MetadataService")
	if service == nil {
		t.Fatal("MetadataService missing")
	}
	for _, rpc := range []struct{ name, input, output string }{{"PrepareVolumeUse", "PrepareVolumeUseRequest", "VolumeResponse"}, {"ReserveInitialization", "InitializationRequest", "InitializationResponse"}, {"GetInitialization", "InitializationRequest", "InitializationResponse"}, {"StartInitialization", "InitializationRequest", "InitializationResponse"}, {"FinishInitialization", "InitializationRequest", "VolumeResponse"}} {
		m := service.Methods().ByName(protoreflect.Name(rpc.name))
		if m == nil || string(m.Input().Name()) != rpc.input || string(m.Output().Name()) != rpc.output || m.IsStreamingClient() || m.IsStreamingServer() {
			t.Fatalf("RPC contract %s: %v", rpc.name, m)
		}
	}
	if (&pb.VolumeResponse{}).ProtoReflect().Descriptor().Fields().Len() != 1 || (&pb.PrepareVolumeUseRequest{}).ProtoReflect().Descriptor().Fields().Len() != 4 {
		t.Fatal("Prepare gained an unsupported credential/nonce field")
	}
	if (&pb.CreateVolumeRequest{}).UseProfile != 0 || (&pb.Volume{}).UseProfile != 0 || (&pb.Volume{}).Initialization != nil || (&pb.InitializationResponse{}).Credentials != nil || (&pb.InitializationState{}).State != 0 || (&pb.InitializationState{}).EffectiveProfile != 0 {
		t.Fatal("additive defaults grant authority")
	}
}

// These bytes are independently fixed from the accepted tags, and matched by the Rust test.
func TestInitializationProtoWire(t *testing.T) {
	checks := []struct {
		message proto.Message
		want    []byte
	}{
		{&pb.CreateVolumeRequest{UseProfile: 2}, []byte{72, 2}},
		{&pb.Volume{UseProfile: 2, Initialization: &pb.InitializationState{}}, []byte{72, 2, 82, 0}},
		{&pb.AttachRequest{UseProfile: 2, TargetNonce: []byte{7}}, []byte{40, 2, 50, 1, 7}},
		{&pb.AttachResponse{TargetHandoff: []byte{7}}, []byte{26, 1, 7}},
		{&pb.InitializationState{State: 3, Operation: "o", Node: "n", Epoch: 300, FirstEpoch: 10, EffectiveProfile: 2}, []byte{8, 3, 18, 1, 'o', 26, 1, 'n', 32, 172, 2, 40, 10, 48, 2}},
		{&pb.PrepareVolumeUseRequest{Volume: "v", Node: "n", FirstEpoch: 10, Profile: 2}, []byte{10, 1, 'v', 18, 1, 'n', 24, 10, 32, 2}},
		{&pb.VolumeResponse{Volume: &pb.Volume{}}, []byte{10, 0}},
		{&pb.InitializationRequest{Volume: "v", FirstEpoch: 10, Operation: "o", Node: "n", ExpectedEpoch: 300, TargetNonce: []byte{7}}, []byte{10, 1, 'v', 16, 10, 26, 1, 'o', 34, 1, 'n', 40, 172, 2, 50, 1, 7}},
		{&pb.InitializationResponse{Volume: &pb.Volume{}, Operation: "o", Epoch: 300, Credentials: &pb.InitializationCredentials{}}, []byte{10, 0, 18, 1, 'o', 24, 172, 2, 34, 0}},
		{&pb.InitializationCredentials{ReplicaToken: []byte{1}, InitializerTicket: []byte{2}, TargetHandoff: []byte{3}}, []byte{10, 1, 1, 18, 1, 2, 26, 1, 3}},
	}
	for _, check := range checks {
		got, err := proto.Marshal(check.message)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, check.want) {
			t.Fatalf("%T wire %v want%v", check.message, got, check.want)
		}
		clone := check.message.ProtoReflect().Type().New().Interface()
		if err := proto.Unmarshal(check.want, clone); err != nil || !proto.Equal(check.message, clone) {
			t.Fatalf("%T decode %v", check.message, err)
		}
	}
}

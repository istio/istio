// Copyright Istio Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package crd

import (
	"fmt"
	"strings"

	"google.golang.org/protobuf/proto"

	"istio.io/istio/pkg/config/schema/resource"
)

// CheckSpecOneofs rejects a spec that sets more than one member of a proto oneof.
// The jsonpb decoder used by FromJSON has no oneof-already-set check: each member
// silently replaces the previous one, so the member with the highest field number
// wins regardless of JSON order. The CRD schema rejects such specs, but a stale CRD
// or offline validation does not, so the validating webhook and istioctl validate
// check the raw spec keys here before trusting the decoded result.
// Like the decoder, both the proto and JSON spellings of a field name count as
// setting the field. Setting the same field under both spellings is also
// rejected, since the decoder silently keeps only the JSON spelling's value.
func CheckSpecOneofs(schema resource.Schema, spec map[string]any) error {
	instance, err := schema.NewInstance()
	if err != nil {
		return err
	}
	msg, ok := instance.(proto.Message)
	if !ok {
		return nil
	}
	oneofs := msg.ProtoReflect().Descriptor().Oneofs()
	for i := 0; i < oneofs.Len(); i++ {
		od := oneofs.Get(i)
		if od.IsSynthetic() {
			// proto3 optional field, not a real oneof
			continue
		}
		var all, set []string
		fields := od.Fields()
		for j := 0; j < fields.Len(); j++ {
			fd := fields.Get(j)
			name := fd.JSONName()
			all = append(all, name)
			v, found := spec[name]
			hasJSON := found && v != nil
			hasProto := false
			if protoName := string(fd.Name()); protoName != name {
				pv, pfound := spec[protoName]
				hasProto = pfound && pv != nil
				if hasJSON && hasProto {
					return fmt.Errorf("field %q cannot be set under both its JSON name %q and proto name %q",
						name, name, protoName)
				}
			}
			if hasJSON || hasProto {
				set = append(set, name)
			}
		}
		if len(set) > 1 {
			return fmt.Errorf("only one of [%s] can be set, but found: %s",
				strings.Join(all, ", "), strings.Join(set, ", "))
		}
	}
	return nil
}

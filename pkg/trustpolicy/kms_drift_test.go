// Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES.  All rights reserved.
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

package trustpolicy_test

import (
	"strings"
	"testing"

	bundleattest "aicr.run/pkg/bundler/attestation"
	"aicr.run/pkg/trustpolicy"
)

// pkg/trustpolicy cannot import the bundler, so it keeps its own list of KMS
// schemes. This holds the two together.
func TestKMSSchemesMatchBundleAttest(t *testing.T) {
	uris := []string{
		"awskms:///arn:aws:kms:us-east-1:111122223333:key/x",
		"gcpkms://projects/p/locations/l/keyRings/r/cryptoKeys/k",
		"azurekms://v.vault.azure.net/k",
		"hashivault://k",
		"AWSKMS:///x",
		"GcpKms://x",
		"file:///k.pem",
		"https://kms.example/k",
		"kms://x",
	}
	for _, uri := range uris {
		t.Run(uri, func(t *testing.T) {
			input := "kind: EvidenceTrustPolicy\napiVersion: aicr.run/v1beta1\nmetadata: {name: t}\n" +
				"spec: {catalogs: [{match: {name: nvidia, source: embedded}, evidence: {signers: [" +
				"{class: community, kms: '" + uri + "'}]}}]}\n"
			_, err := trustpolicy.Read(t.Context(), "p", strings.NewReader(input), "")
			want := bundleattest.ValidateSigningKeyRef(uri)
			if (err == nil) != (want == nil) {
				t.Errorf("Read() error = %v, ValidateSigningKeyRef() = %v", err, want)
			}
		})
	}
}

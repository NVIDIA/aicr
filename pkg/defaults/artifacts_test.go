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

package defaults

import "testing"

// largestObservedGrypeResult is the size of Grype 0.122.1's JSON for
// nvcr.io/nvidia/mellanox/doca-driver linux/amd64, an image stock AKS recipes
// deploy (#4683). Most of it is matches Grype itself suppresses, which
// aicr assess reports, so the file cannot be trimmed before it is read.
const largestObservedGrypeResult = 170_713_922

func TestScanResultBytesFitsStockImageScans(t *testing.T) {
	if ScanResultBytes <= largestObservedGrypeResult {
		t.Errorf("ScanResultBytes = %d, want more than %d, the largest Grype result seen for a stock recipe image",
			ScanResultBytes, largestObservedGrypeResult)
	}
}

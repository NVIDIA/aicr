# Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES.  All rights reserved.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Identity the weekly image scan (.github/workflows/vuln-scan-images.yaml) uses
# to log in to Google's us-docker.pkg.dev/gce-ai-infra registry. It holds no
# role in this project; Google decides whether it may read those images. Only
# that workflow gets the image-scan value (federation.tf).
resource "google_service_account" "image_scan_read" {
  account_id   = "image-scan-read"
  display_name = "Weekly image scan: Google registry login"
}

resource "google_service_account_iam_member" "image_scan_read_impersonation" {
  service_account_id = google_service_account.image_scan_read.id
  role               = "roles/iam.workloadIdentityUser"
  member             = "principalSet://iam.googleapis.com/${google_iam_workload_identity_pool.github_pool.name}/attribute.repository/image-scan"
}

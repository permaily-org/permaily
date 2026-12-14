# What production runs. Public on purpose: permaily-verify reads the same values
# from the live service. Change it in the pull request that follows a release
# (docs/operations.md).

# Every release that has a KMS key of its own, by PCR0. Only that release's
# image can use its key, and nobody can change that (ADR 0013). Add a release
# before handing it the root secret; remove one to delete its key once no
# rollback to it is planned. Never remove the release that is running.
release_keys = {
  "v0.18.3" = "1225c8ae5e8becc27a0400d7f6d0582c327a8e3b7d28bb1a8ab86138fb242b14a09407df986afd0b67a9268de06c430e"
  "v0.18.4" = "a1972b307fb9c7536a804499e42c3cb53ff1ed49584d085a9cf3877a808b01d6dd5b98eb029356655ff86c62f24439d6"
  "v0.18.5" = "3f43750a026aa129fe4552a42ebd2e2a67c42401ee2fc7a400001b5860ac7792177b0e065b1caf57465953ab34a66566"
  "v0.19.0" = "60e6627393931e13d99cdf37e7945518912f2b9e34f24cd8efd2898d0f2fc40c23e49890449c48201ab67aca350d380a"
}

# Where senders send SMTP TLS reports: the "TLS reports" mailbox the super admin
# made after v0.12.0 (docs/operations.md). Public on purpose.
tls_rpt_address = "skr25i9u9s364ra7a6a9@inbox.permaily.com"

# The drift check's image in ECR (docs/operations.md, "The drift check"). Public on purpose.
drift_image_digest = "sha256:e827d6524fe50c94d08174a479d02b2de8fdef571b4debcb39f4a9a06a016106"

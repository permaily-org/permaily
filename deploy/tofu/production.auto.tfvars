# What production runs. Public on purpose: permaily-verify reads the same values
# from the live service. Change it in the pull request that follows a release
# (docs/operations.md).

# Every release that has a KMS key of its own, by PCR0. Only that release's
# image can use its key, and nobody can change that (ADR 0013). Add a release
# before handing it the root secret; remove one to delete its key once no
# rollback to it is planned. Never remove the release that is running.
release_keys = {
  "v0.19.1" = "f271497ae05185fcc0dc85a5d04bf4a05bd991fb64bb97c814649e41f4704753490be7743e2e601c6404d1eb0dd46bda"
  "v0.20.0" = "a257fd07b4124928a6f3512c6f44adb631d0c6f19dc16f624234c5f0036b8119798a9f8efb56481d2024c3b0e62d77aa"
  "v0.21.0" = "5fccae6a9744d136849ab8cb51b08d71795f881389d6c4db50e3b221a3dbb9c2a6a6bfefb197499a48e877e94126cc66"
  "v0.21.1" = "9cc2f8d6eb216cf8af76b12aa9638619eb0540945c8d2e794249446227644f5bc144e23ece800321c0994d413a82122f"
  "v0.22.0" = "24f576252e78615c372e3ab2a7dbeac8fef773b0daa9deb6f7e2a4d24a9eeb39cc1a36bc782d96a05bd1603e954cb54b"
  "v0.22.1" = "bcdaaafa10a8dfdcf142343b7ed0c3a453f1d8063c0fe402875cfc8eb517149444fbc4012f4c31c2f7a7390f5b70ed47"
  "v0.23.0" = "6ba93c2d1889f1be0981628fe51b3428fa270224272103110d5a09ede1960e36683fa50c8c33b41fc740256d20d22e7a"
  "v0.23.1" = "22472b399c2c8b8ab6ea97e7caac762e9b747f66ffc9ad32d187a418cb3fbb9695d447d3198ff3371a6523e5061dcd05"
  "v0.24.0" = "cd7f3d317f5f49339dd4c21f7bc3c71056d3c8ad26a7f075a1993a08d33b8a47702ebdb5901fa624d7461863312ee3a4"
}

# Where senders send SMTP TLS reports: the "TLS reports" mailbox the super admin
# made after v0.12.0 (docs/operations.md). Public on purpose.
tls_rpt_address = "skr25i9u9s364ra7a6a9@inbox.permaily.com"

# The drift check's image in ECR (docs/operations.md, "The drift check"). Public on purpose.
drift_image_digest = "sha256:e827d6524fe50c94d08174a479d02b2de8fdef571b4debcb39f4a9a06a016106"

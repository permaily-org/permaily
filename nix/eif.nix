# Assembles the enclave image (EIF) and its PCRs.
#
# Everything that goes into the image is fixed:
#   - kernel, kernel config, cmdline, init and nsm.ko: AWS's prebuilt blobs
#     from aws-nitro-enclaves-cli (trusting AWS is in scope). Using the prebuilt
#     init (instead of compiling it) keeps PCRs independent of the build host.
#     Pinned in aws-blobs.nix and described in aws-blobs.json.
#   - rootfs: only the static permaily-enclave binary, copied flat. No
#     /nix/store paths end up in the image.
#   - entrypoint and environment: below, one argument per line (AWS init splits
#     /cmd and /env on newlines).
{ lib, runCommand, jq, nitro, awsBlobs, enclaveBin, acmeDirectory
, staging ? false
, gomemlimit ? "1536MiB"
  # deploy/enclave.json; only the flake's check of the staging mode gives
  # another (staging-mode-refused).
, enclaveConfig ? builtins.fromJSON (builtins.readFile ../deploy/enclave.json)
}:

let
  # Runtime configuration compiled into the image (and therefore into PCR0).
  # Edit deploy/enclave.json, never pass configuration from the parent instance.
  # A staging image is a deployment of its own: the "staging" object replaces
  # the values that keep it apart from production (its storage, and which
  # builds may receive its root secret).
  # Its "model" object holds only what it changes of the model's (the
  # month's limit, the day's alarm and the evaluations' project), so the two
  # are merged; so is its "providers" object (its test subjects).
  base = enclaveConfig;
  config = base // lib.optionalAttrs staging (base.staging // {
    model = base.model // (base.staging.model or { });
    providers = base.providers // (base.staging.providers or { });
  });
  model = config.model;
  providers = config.providers;
  # The explicit staging mode (ADR 0042): open with no legal determination,
  # for a staging image's test subjects alone. A production image never
  # compiles it: it does not evaluate (the flake's staging-mode-refused),
  # and the binary refuses it outside the staging deployment too.
  stagingMode = providers.staging_mode or false;
  stagingModeArg = assert lib.assertMsg (!stagingMode || staging)
    "providers.staging_mode is only for a staging image (.#eif-staging): a production image never compiles it (ADR 0042)";
    "-providers-staging-mode=${lib.boolToString stagingMode}";
  # A list or an object as one argument: builtins.toJSON writes it on one
  # line, its keys sorted; an empty list is left out with its flag.
  json = value: if value == [ ] then "" else builtins.toJSON value;
  # An empty value is left out: AWS's init splits the entry point on newlines.
  flag = name: value: lib.optionals (value != "") [ name value ];

  blobs = awsBlobs;

  rootfs = runCommand "permaily-enclave-rootfs" { } ''
    mkdir -p $out
    cp ${enclaveBin}/bin/permaily-enclave $out/permaily-enclave
  '';

  image = nitro.buildEif {
    name = "permaily-enclave";
    version = "0";
    arch = "aarch64";
    kernel = "${blobs}/Image";
    kernelConfig = "${blobs}/Image.config";
    cmdline = lib.removeSuffix "\n" (builtins.readFile "${blobs}/cmdline");
    init = "${blobs}/init";
    nsmKo = "${blobs}/nsm.ko";
    copyToRoot = rootfs;
    copyToRootWithClosure = false;
    entrypoint = lib.concatStringsSep "\n" ([
      "/permaily-enclave"
      "-domain" config.domain
      "-acme-directory" acmeDirectory
      "-mta-sts-mode" config.mta_sts_mode
      "-aws-region" config.aws_region
      "-aws-account" config.aws_account_id
      "-dynamodb-table" config.dynamodb_table
      "-s3-bucket" config.s3_bucket
      "-admin-token-sha256" config.admin_token_sha256
      "-release-repository" config.release_repository
      "-release-repository-id" config.release_repository_id
      "-release-owner-id" config.release_owner_id
      "-release-workflow" config.release_workflow
    ]
    ++ flag "-release-ref" config.release_ref
    ++ flag "-release-ref-prefix" config.release_ref_prefix
    ++ flag "-anchor-bucket" config.anchor_bucket
    ++ flag "-anchor-retention-days" (toString config.anchor_retention_days)
    ++ flag "-mail-from" (config.mail_from or "")
    ++ flag "-super-admin" (config.super_admin or "")
    # The model (ADR 0028): an empty organisation or project pins none; the
    # boolean is one argument, as Go's flag package reads it.
    ++ flag "-model-organization" model.organization
    ++ flag "-model-project" model.project
    ++ [
      "-model-zero-data-retention=${lib.boolToString model.zero_data_retention}"
      "-model-month-limit-usd" (toString model.month_limit_usd)
      "-model-day-alarm-usd" (toString model.day_alarm_usd)
      "-model-account-day-usd" (toString model.account_day_usd)
    ]
    # Reading mail from providers (ADR 0042): read by the enclave and
    # dormant until its opening release; the booleans one argument each.
    ++ [
      "-providers-open=${lib.boolToString providers.open}"
      "-providers-outlook-open=${lib.boolToString providers.outlook_open}"
      "-providers-uses" (json providers.uses)
      stagingModeArg
    ]
    ++ flag "-providers-google-client-id" providers.google.client_id
    ++ flag "-providers-microsoft-client-id" providers.microsoft.client_id
    ++ flag "-providers-determination" (json providers.determination)
    ++ flag "-providers-test-subjects" (json (providers.test_subjects or [ ])));
    env = "GOMEMLIMIT=${gomemlimit}";
  };
in
runCommand "permaily-eif" { nativeBuildInputs = [ jq ]; } ''
  mkdir -p $out
  cp ${image}/image.eif $out/permaily.eif
  jq '{PCR0, PCR1, PCR2}' ${image}/pcr.json > $out/pcrs.json
  (cd $out && sha256sum permaily.eif pcrs.json > SHA256SUMS)
  cat $out/pcrs.json
''

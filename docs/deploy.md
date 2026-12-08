# Deploying rudolph-web

rudolph-web runs as a single arm64 Lambda behind a Lambda Function URL, optionally fronted by
CloudFront for a custom domain. Idle, it costs nothing.

```
 Browser ──HTTPS──▶ [CloudFront + ACM, optional] ──▶ Lambda Function URL (auth: NONE)
                                                          │
                                                      cmd/lambda
                                             ┌────────────┴─────────────┐
                                             ▼                          ▼
                                    SSM Parameter Store        DynamoDB (Rudolph's tables)
                                    (client secret, cookie key)   GetItem / Query; writes only
                                                                  with enable_editing
```

Everything is in `deployments/`:

```
deployments/terraform_modules/rudolph_web/   the module
deployments/environments/example/            an environment that sources it
deployments/terraform_test.go                static checks, run by `go test ./...`
```

---

## Getting ready

You only do this once.

### Tools

* **Go** 1.27 or newer (`go.mod` names the toolchain, which the `go` command downloads when yours is older), for `make plan` as well as `make deploy`: both check the environment with Go before running Terraform.
* **Terraform** 1.10 or newer (tested with 1.17), with the `hashicorp/aws` provider `~> 6.72`.
* **AWS CLI**, authenticated as a role that may create Lambda functions, IAM roles, SSM parameters,
  CloudWatch log groups and, if you enable it, CloudFront distributions, ACM certificates and
  Route 53 records, and with [access logs](#cloudfront-access-logs) or [the WAF](#the-waf) what those sections list. With a cost budget (see [The monthly cost budget](#the-monthly-cost-budget)) the role also needs `budgets:ViewBudget`, `budgets:ModifyBudget`, `budgets:TagResource`, `budgets:UntagResource` and `budgets:ListTagsForResource`; the tag permissions are needed because the provider's default tags are applied to the budget.
* An **S3 bucket** for the Terraform state. It must already exist. Terraform also keeps its state lock there; see [State locking](#state-locking).

### A Rudolph deployment

rudolph-web reads Rudolph's DynamoDB table. Note its name (`<rudolph prefix>_rudolph_store` by
default) and, if the table is encrypted with a customer managed KMS key, that key's ARN.

The function reads the table named by its `RUDOLPH_WEB_DYNAMODB_TABLE` environment variable. The machine list, machine detail, machine rules and global rules come from it; the machine list needs Rudolph's `DataType_SerialKey` and `DataType_HostnameKey` indexes and the policy filter on global rules needs `GlobalRulePolicy_SK`; each fails against a Rudolph table without its index. Execution events come from Rudolph's events table, named by `RUDOLPH_WEB_EVENTS_TABLE` (it needs the `Fleet_TS`, `Decision_TS` and `TeamID_TS` indexes); the top blocked and top allowed lists come from the same table, from the snapshots Rudolph's ranker writes (a Rudolph version with the ranker; until its first run each list says it has not been computed yet). The top unknown lists need a Rudolph whose ranker also writes `Unknown`, `UnknownBlocked` and `UnknownAllowed`; see [Upgrading: top unknown binaries](#upgrading-top-unknown-binaries). File access events come from the same table (`Fleet_TS` and `Decision_TS`) and need Rudolph 85eee68 or later; see [Upgrading: file access events](#upgrading-file-access-events). The fleet health and Lockdown readiness pages read the snapshot Rudolph's fleet job writes to the same table once a day, and the machine page counts a Mac's unknown binaries from the markers eventupload writes there; both need a Rudolph with the fleet job; see [Upgrading: fleet health pages](#upgrading-fleet-health-pages). Without the events table these pages return 503. Without `RUDOLPH_WEB_DYNAMODB_TABLE` every data page returns 503, while authentication, authorization and everything else in this guide still work.

The Terraform module sets `RUDOLPH_WEB_DYNAMODB_TABLE` from `dynamodb_table_name` and `RUDOLPH_WEB_EVENTS_TABLE` from `events_dynamodb_table_name` (Rudolph's `events_dynamodb_table_name` output, typically `<rudolph prefix>_rudolph_events`; leave it empty if your Rudolph has no events table). The reader only calls `dynamodb:Query`, `dynamodb:GetItem` (for the group registry, also read on the machine page for the client modes of the Mac's groups, the global config on the machine page and `/admin/config`, the fleet job's stale threshold on `/fleet`, and the top list and fleet pointers) and `dynamodb:BatchGetItem` (for the sensor data of a page of a group's members), which the `ReadRudolphStore` and `ReadRudolphEvents` statements below allow. The events table is encrypted with the same key as the store table, so `dynamodb_kms_key_arn` covers both.

While editing is off, the pages offer Rudolph CLI commands to copy (block or allow a file from an event or a top list, grouped by rule type: signing ID first, then team ID, CDHash for events, and binary, with only the types the file's identifiers fit; a Mac's configuration and temporary monitor mode, removing a rule). Set `cli_env` (the module sets `RUDOLPH_WEB_CLI_ENV` from it) to the Rudolph environment name, e.g. `prod`, so each command starts with `ENV=prod rudolph`; left empty, the commands start with `rudolph` and the operator's shell supplies `ENV`. Apart from [editing](#editing), which is on unless you set `enable_editing` to `false` and is open to `Rudolph.Admin` only, the web view itself never writes anything.

Each top list page shows when the list was generated and warns when it is older than `top_list_stale_after` (the module sets `RUDOLPH_WEB_TOP_LIST_STALE_AFTER` from it; whole hours from `1h` to `168h`, default `3h`). The default suits a ranker that runs every hour around the clock: the warning means about three runs were missed. If Rudolph's ranker runs on a schedule, fit the threshold to it. For example, with the ranker running hourly on weekdays from 7am to 5pm, a list is normally up to 14 hours old overnight and about 62 hours old over a weekend. `15h` warns about missed weekday runs but also warns every weekend; `63h` never warns on a healthy schedule, at the cost of noticing a stopped ranker only after days.

The fleet health and readiness pages show when Rudolph's fleet job generated the snapshot they read and warn when it is older than `fleet_stale_after` (the module sets `RUDOLPH_WEB_FLEET_STALE_AFTER` from it; whole hours from `1h` to `336h`, default `26h`). The default suits the job's default schedule, once a day: the warning means a run was missed. If Rudolph's `fleet_schedule_expression` skips days, such as weekdays only, raise it to just over the longest gap. With `fleet_function_name` set, admins can also start the job from the page instead of waiting for its schedule (see [Running the fleet job from the web view](#running-the-fleet-job-from-the-web-view)). The job lists a Mac under Version when its Santa release is below the minimum Santa version, described next. A run uses the minimum stored when it starts, so after a change `/fleet` warns that the last run used another minimum than the one in force now, naming both, until the job has run again.

The machine list and each machine page mark a Mac "update needed" when the Santa release it reports is below the minimum Santa version, and the machine page names the minimum. Santa 2026.9 fixed ways for a local user to pause enforcement, so a Mac on an older release should be updated. The minimum is not a setting of this deployment: it is Rudolph's stored fleet health setting (`FleetHealth` / `Config`, attribute `MinSantaVersion`), the same value Rudolph's fleet job reads, so the marker and the fleet's Version list go by one minimum. With nothing stored it is Rudolph's default, `2026.9`; `off` turns the marker and the Version list off. Change it with `rudolph fleet min-santa-version (<version> | off | --default)` or, with editing on, on `/admin/config` (see [The minimum Santa version](#the-minimum-santa-version)). The web view compares releases with Rudolph's own parser, exactly as the fleet job does: by year and month only, so `2026.10` is above `2026.9`, and a minimum of `2026.10.1` marks the same Macs as `2026.10`. A Mac whose reported version is empty or cannot be read gets no marker. The machine pages read the setting with one `GetItem` and reuse it for 60 seconds, so a change made with the CLI shows within a minute; a change made on `/admin/config` shows at once. When the setting cannot be read the pages still render, marking Macs below the default, and the failure is logged. The "legacy client" marker below 2026.8 is unchanged and independent of this setting.

Pages show each time in the viewer's own time zone, converted in the browser, followed by UTC in brackets: a viewer in Asia/Tokyo sees `2026-09-17 20:55 JST (2026-09-17 11:55:00 UTC)`, one in America/New_York sees `2026-09-17 07:55 EDT (2026-09-17 11:55:00 UTC)`, and one whose browser is in UTC sees UTC only. There is nothing to configure. The server renders UTC only; one small inline script, the only script the pages run, rewrites the text of each time and does nothing else, and the CSP allows it by its SHA-256 hash alone (`script-src 'sha256-…'`). If the script does not run, the pages still work and show UTC only. The short zone name (`JST`, or `GMT+9` in some locales) comes from the browser's language settings. Dates that are UTC days, such as the machine list's last seen and the top lists' windows, stay in UTC.

#### Upgrading: local time now comes first

Earlier releases showed UTC first with the viewer's time in brackets; times now show the viewer's time first and UTC in brackets. There is nothing to change in the environment: the next deploy ships the new script and the CSP hash that matches it.

#### Upgrading from a release with `display_time_zone`

`display_time_zone` is removed. Before planning, remove `display_time_zone = var.display_time_zone` from your environment's `main.tf`, or Terraform fails with "Unsupported argument"; also delete the variable from `_variables.tf` and `config.auto.tfvars.json`. The old function keeps showing the configured zone until you apply; the apply deploys the new build and removes `RUDOLPH_WEB_DISPLAY_TIME_ZONE` from the function.

#### Upgrading: fleet health pages

This release adds the fleet health pages (`/fleet`, `/fleet/health/<list>`), the Lockdown readiness pages (`/fleet/readiness`, `/fleet/readiness/macs`), a Mac's unknown binaries (`/machines/<id>/unknown` and the figure on its page), and, with editing on, holiday mode and adding ready Macs to a Lockdown group (see [Editing](#editing)). In order:

1. **Deploy Rudolph's upgrade step 28 first** ("Fleet health and Lockdown readiness" in Rudolph's `docs/deploy.md`): it creates the fleet job, which writes what these pages read, and makes eventupload write the unknown markers. Against an older Rudolph the pages work but have nothing to show.
2. **Add the new variable.** `make plan`, `make deploy` and `make justdeploy` refuse an existing environment until it has `fleet_stale_after`, as `envcheck` requires (see [Upgrading an existing environment](#upgrading-an-existing-environment)): add the `fleet_stale_after` variable to its `_variables.tf`, the `fleet_stale_after = var.fleet_stale_after` argument to its `module "rudolph_web"` block, and `"fleet_stale_after": "26h"` to its `config.auto.tfvars.json`.
3. **Run `terraform apply`** (`make deploy`). With `enable_editing` on, the plan adds `FleetHealth` to the `dynamodb:LeadingKeys` of `WriteRudolphRules`, which holiday mode writes; without that, setting or ending a holiday from the page fails with `AccessDeniedException`. It also updates the function's code and adds `RUDOLPH_WEB_FLEET_STALE_AFTER` to its environment. Reading needs nothing new: the role already reads both tables. With `enable_editing` set to `false` there is no IAM change.

What to expect afterwards:

- Until the fleet job's first run the fleet pages say "The fleet lists have not been computed yet". The job runs once a day; Rudolph's step 28 says how to run it once by hand.
- The health lists and counts are accurate from that first run.
- The 7-day unknown counts are accurate 7 days after Rudolph's deploy, and the 30-day counts and the readiness buckets after 30 days. Until a Mac has been observed for 30 days it is Unmeasured, so for the first 30 days no Mac is Ready and no Mac can be added to a Lockdown group from the page.

#### Upgrading: minimum Santa version

An earlier release added the "update needed" marker with a setting of the web view's own, the `min_santa_version` variable (`RUDOLPH_WEB_MIN_SANTA_VERSION` on the function). That setting is gone again: the minimum is Rudolph's stored setting now. Follow [Upgrading: editable minimum Santa version](#upgrading-editable-minimum-santa-version) below; an environment that never added the variable has nothing to add.

#### Upgrading: editable minimum Santa version

The minimum Santa version is now one stored value, Rudolph's fleet health setting, which this release reads and, with editing on, changes on `/admin/config`. The `min_santa_version` variable and `RUDOLPH_WEB_MIN_SANTA_VERSION` are removed. In order:

1. **Deploy Rudolph's upgrade step 32 first** ("Editable minimum Santa version" in Rudolph's `docs/deploy.md`): from then on its fleet job reads the stored value, and its CLI has `rudolph fleet min-santa-version`. Against an older Rudolph the web view would store a value the fleet job does not read.
2. **Remove `min_santa_version` from the environment**: the variable from its `_variables.tf`, the argument from the `module "rudolph_web"` block in its `main.tf`, and the value from its `config.auto.tfvars.json`. `make plan`, `make deploy` and `make justdeploy` refuse the environment until all three are gone, as `envcheck` requires (see [Upgrading an existing environment](#upgrading-an-existing-environment)); Terraform itself would only warn about the leftover value. Then run `make deploy`: the plan updates the function's code and removes `RUDOLPH_WEB_MIN_SANTA_VERSION` from its environment, and changes nothing else.
3. **If the environment set a value other than the default, store it once**: `rudolph fleet min-santa-version <version>` (or `off`, which is what an empty `min_santa_version` meant), or the form on `/admin/config`. With nothing stored the default, `2026.9`, applies, as it did for an environment that kept the variable's default.

There is no IAM change. The web role already has what this needs: `ReadRudolphStore` allows `dynamodb:GetItem` on the store table by any key, which reads `FleetHealth` / `Config`, and with `enable_editing` on `WriteRudolphRules` already allows `dynamodb:UpdateItem` on the `FleetHealth` partition, granted for holiday mode, and `AppendRudolphAudit` the audit entry. The minimum is one more attribute of the item the holiday is stored in.

What to expect afterwards:

- A function that is still running with `RUDOLPH_WEB_MIN_SANTA_VERSION` set, such as one updated by code only, ignores it and logs one line at each cold start saying where the setting went.
- Between steps 2 and 3 the pages mark Macs below the default.
- Releases are now compared by year and month only, as the fleet job always compared them. An environment that had set a patch release, such as `2026.10.1`, marked Macs on `2026.10.0`; it no longer does, and neither did the fleet's Version list.
- After a change, `/fleet` warns that the last fleet run used another minimum until the job has run again.

### A domain (optional)

Only needed for `enable_cloudfront = true`. Without it the deployment is reachable at its Function
URL, `https://<id>.lambda-url.<region>.on.aws`, which is a perfectly good address for an internal
admin tool.

---

## The Entra ID app registration

In **Microsoft Entra admin center → App registrations → New registration**:

1. **Single tenant.** Multi-tenant is rejected by the app: it pins `tid` to your tenant.
2. **Redirect URI**, platform *Web*:
   * `https://<host>/auth/callback` — the deployed host, exactly as users reach it.
   * `http://localhost:8080/auth/callback` — for local development.

   If you are deploying with a Function URL and do not know the host yet, come back after the first
   apply; see [First deploy](#first-deploy) below.
3. **Front-channel logout / post-logout redirect URI.** If you set `post_logout_redirect_url`,
   register that exact URL here as well. Entra silently ignores an unregistered
   `post_logout_redirect_uri` and leaves the user on its own signed-out page.
4. **Certificates & secrets → New client secret.** Copy the value now; it is shown once. It goes
   into Parameter Store, never into Terraform.
5. **App roles → Create app role**, twice, both *Users/Groups*:
   * `Rudolph.Viewer` — the read pages.
   * `Rudolph.Admin` — the admin-only routes, and with [editing](#editing) the forms that change rules, temporary client modes and device groups; includes Viewer.

   The value must match exactly; the app reads them from the `roles` claim.
6. **Enterprise applications → your app → Properties → Assignment required: Yes.** Then
   **Users and groups → Add user/group** and assign the roles. Without assignment required, anyone
   in the tenant can sign in; they will see 403 on every page, but they can sign in.

Role changes take effect at the next sign-in, which is at most one `session_ttl` away.

---

## Create the environment

```sh
export ENV=prod
make init-env
```

That copies the example into `deployments/environments/prod/`. Edit two files:

* **`_backend.tf`** — the state bucket, key, region and KMS key (keep `use_lockfile = true`; see [State locking](#state-locking)), and the region of the two AWS
  providers. Keep the `aws.us_east_1` alias even if you deploy elsewhere and disable CloudFront:
  CloudFront certificates only exist in us-east-1, and the module declares that provider.
* **`config.auto.tfvars.json`** — the settings, documented in
  [the example environment's README](../deployments/environments/example/README.md).

At a minimum set `aws_account_id`, `region`, `prefix`, `tenant_id`, `client_id` and
`dynamodb_table_name`, and `events_dynamodb_table_name` to show execution events and the top lists. Set `cli_env` too if the copy-and-paste commands should name the Rudolph environment.

Environment directories hold the account ID, the tenant and client IDs and the domain, so Git never sees them: the repository's `.gitignore` ignores everything under `deployments/environments/` except `example/`, and `make init-env` also writes a `.gitignore` of `*` into the new directory. Keep your own copy of an environment's `_backend.tf` and `config.auto.tfvars.json` somewhere safe; they are not in the repository.

### Upgrading an existing environment

`make init-env` copies the example's `main.tf` and `_variables.tf` once, so an environment created before a release that added a module variable (for example `top_list_stale_after`) lacks its declaration and module argument. Terraform then only warns "Value for undeclared variable" about the value in `config.auto.tfvars.json`, and plans and applies without the setting. `make plan`, `make deploy` and `make justdeploy` therefore run `go run ./cmd/envcheck deployments/environments/$ENV` first and refuse to go on when the environment:

* does not declare, in any `.tf` file, a variable the example's `_variables.tf` declares;
* has no `module "rudolph_web"` block, or its block does not set an argument the example's `main.tf` sets (`source` and `version`, which choose where the module comes from, are not compared);
* sets a value in `config.auto.tfvars.json`, another `*.auto.tfvars.json` file or `terraform.tfvars.json` that it does not declare;
* still has a setting a release removed, whether declared as a variable, passed to a module (override files included) or set in one of those variable files. Today that is `min_santa_version`; the refusal names each file and says where the setting went.

Variables and module arguments of your own that the example does not have are allowed, and module arguments set in override files (`override.tf`, `*_override.tf`, `override.tf.json`, `*_override.tf.json`) count, as Terraform merges them in. Apart from those override files, the check reads `.tf` files only, not `.tf.json`, and only JSON variable files, not `.tfvars` ones. Like Terraform, it skips hidden files (names starting with `.`), backup files ending in `~` and lock files named `#...#`, and the `"//"` comment key in JSON variable files. `make tf-init` and `make destroy` are not checked. The check runs with Go, so `make plan` now needs Go installed, as `make deploy` already did. To fix a refused environment, compare it with the example:

```sh
diff -u deployments/environments/example/main.tf deployments/environments/$ENV/main.tf
diff -u deployments/environments/example/_variables.tf deployments/environments/$ENV/_variables.tf
```

If the environment has no customisations, copy the example's `main.tf` and `_variables.tf` over it; otherwise add the missing declarations and module arguments by hand. Then run `make plan` again and check the plan picks up the settings. Copying the new `_variables.tf` turns editing on in an environment that does not set `enable_editing`; see [Upgrading: editing is now on by default](#upgrading-editing-is-now-on-by-default).

### The monthly cost budget

Set `monthly_budget_usd` (for example `10`) and `budget_alert_emails` to give rudolph-web its own AWS Budgets cost budget. It emails every address when actual spend passes 80% and 100% of the amount, and when forecast spend for the month passes 100%. `0`, the default, creates no budget, and a budget above `0` with no addresses fails the plan.

The deploying role needs `budgets:ViewBudget`, `budgets:ModifyBudget`, `budgets:TagResource`, `budgets:UntagResource` and `budgets:ListTagsForResource`. The tag permissions are needed because the provider's default tags are applied to the budget itself.

A budget **only alerts**: it never stops, throttles or caps anything, and rudolph-web keeps running and costing money past it.

The account may hold other resources, so the budget counts only costs tagged `Name = rudolph-web`, which every rudolph-web resource carries (the module's own tags and the provider default tag in `_backend.tf`; do not override `Name` in `tags`). AWS ignores a tag in budgets until it is a cost allocation tag: once, in the management (payer) account, open Billing and Cost Management, Cost allocation tags, and activate the user-defined tag `Name`. It only appears there after a tagged resource has existed for a while (up to a day), it only counts costs from activation onwards, and until it is active the budget reports nothing.

### Alarms

The module creates three CloudWatch alarms on the function's `AWS/Lambda` metrics, so that a broken deploy (a bad SSM parameter, a Rudolph pin update, editing writes refused by IAM) is noticed without someone opening the site:

| Alarm | Fires when |
|---|---|
| `<prefix>_rudolph_web_errors` | `Errors` is at least 1 in 5 minutes: the function crashed or timed out. Pages answered with 4xx or 5xx are not Lambda errors. |
| `<prefix>_rudolph_web_throttles` | `Throttles` is at least 1 in 5 minutes: Lambda refused invocations at the concurrency limit. |
| `<prefix>_rudolph_web_duration` | The slowest invocation in 5 minutes (`Duration`, Maximum) took at least 80% of `lambda_timeout_seconds` (8 seconds at the default 10). |

Periods with no invocations do not fire them. Set `alarm_sns_topic_arn` to an SNS topic to be notified when an alarm fires and again when it recovers; it can be the topic Rudolph's own alarms notify (Rudolph's `alarm_sns_topic_arn`). Empty, the default, creates the alarms with no actions: they are visible in CloudWatch but notify no one, as Rudolph's are without a topic. The deploying role needs `cloudwatch:PutMetricAlarm`, `cloudwatch:DescribeAlarms`, `cloudwatch:DeleteAlarms`, `cloudwatch:ListTagsForResource` and `cloudwatch:TagResource`.

Cost: CloudWatch standard alarms cost about 0.10 US dollars each a month, so about 0.30 US dollars a month for the three; the `AWS/Lambda` metrics themselves are free.

#### Upgrading: alarms

This release adds the three alarms and the `alarm_sns_topic_arn` variable. `make plan`, `make deploy` and `make justdeploy` refuse an existing environment until it has the new setting (see [Upgrading an existing environment](#upgrading-an-existing-environment)): add the `alarm_sns_topic_arn` variable to its `_variables.tf`, the `alarm_sns_topic_arn = var.alarm_sns_topic_arn` argument to its `module "rudolph_web"` block, and `"alarm_sns_topic_arn": ""` to its `config.auto.tfvars.json`, or set that value to Rudolph's alarm SNS topic ARN to be notified. The plan then adds the three alarms and changes nothing else.

### State locking

The example's `_backend.tf` sets `use_lockfile = true`: while a plan or apply runs, Terraform holds a lock object, `<key>.tflock`, next to the state in the state bucket (for the example, `rudolph-web-example.tfstate.tflock`), and a second plan or apply against the same state waits for it or fails with "Error acquiring the state lock" instead of writing the state at the same time. It needs Terraform 1.10 or newer, which `versions.tf` already requires, and no DynamoDB table.

The role that runs Terraform needs, on the lock object (`arn:aws:s3:::<state bucket>/<key>.tflock`), `s3:GetObject`, `s3:PutObject` and `s3:DeleteObject`, besides what it already has on the state object itself. The lock object is encrypted like the state, so with `kms_key_id` set the role also needs `kms:GenerateDataKey` and `kms:Decrypt` on that key, which it already uses for the state. If a run is killed and leaves the lock behind, `terraform -chdir=deployments/environments/$ENV force-unlock <lock ID>` removes it; make sure nothing else is running first.

### The provider lock file

`deployments/environments/example/.terraform.lock.hcl` is committed. It pins the `hashicorp/aws` release the example was tested with and records its package hashes for `linux_amd64`, `darwin_arm64` and `darwin_amd64`, so `terraform init` installs that build and refuses one that does not match. `make init-env` copies it into a new environment; every other `.terraform.lock.hcl` stays gitignored, like the environments themselves.

To move to a newer `hashicorp/aws` release within the `versions.tf` constraint, or after changing the constraint, refresh it in the example and commit it:

```sh
cd deployments/environments/example
terraform init -backend=false -upgrade
terraform providers lock -platform=linux_amd64 -platform=darwin_arm64 -platform=darwin_amd64
```

`init -upgrade` picks the newest matching release and installs the module, which `providers lock` needs; `providers lock` then adds the hashes of all three platforms, so the file works wherever a deploy runs and not only on the computer that wrote it. Run `go test ./deployments` and `make tf-check`, then copy the new file into each environment (`cp deployments/environments/example/.terraform.lock.hcl deployments/environments/$ENV/`) and run `make tf-init`.

`terraform init` on any other platform (`linux_arm64`, say) finds no hash for it in `.terraform.lock.hcl`, adds that platform's hash itself and so changes the file. Commit that change only if the platform is one deploys run on; otherwise refresh the file with the `providers lock` command above, adding `-platform=` for the new platform if it should stay.

### CloudFront access logs

With `enable_cloudfront` on, set `"enable_cloudfront_logging": true` to keep CloudFront's access logs: one line per request through the distribution, with the time, the viewer's IP address, the path, the status and the edge location. They are delivered with CloudFront standard logging v2 to an S3 bucket the module creates for them, `<prefix>-rudolph-web-cf-logs-<account ID>`, in us-east-1 whatever the deployment's region, because CloudFront's log deliveries can only be set up there. A prefix S3 would refuse in a bucket name (capitals, `_` or other characters, more than 30 characters, or starting with one of S3's reserved prefixes `xn--`, `sthree-` or `amzn-s3-demo-`), such as `my_org` or `Prod`, gives `<prefix lowercased, other characters as -, cut to 24, with rw- in front if it would still start with a reserved prefix>-rw-cf-logs-<8 hex characters of the prefix's SHA-1>-<account ID>` instead, for example `my-org-rw-cf-logs-<hash>-<account ID>`; the hash keeps `my_org` and `my-org` apart. The log delivery names are cut short with a hash the same way when the prefix is longer than 29 characters. The bucket:

* blocks all public access (all four public access block settings) and keeps ACLs disabled, explicitly (`aws_s3_bucket_ownership_controls` with `BucketOwnerEnforced`, rather than relying on S3's default); logging v2 writes through the bucket policy, which admits only the log delivery service (`delivery.logs.amazonaws.com`) acting for this account (`aws:SourceAccount`) and this deployment's delivery source (`aws:SourceArn`), and denies every request not made over TLS;
* is encrypted with SSE-S3 (`AES256`);
* is not versioned, and its lifecycle rule deletes each log `cloudfront_log_retention_days` after it is written (default `180`; it must be 1 or more) and aborts multipart uploads left incomplete for a day.

Logs are written in W3C format, the layout of CloudFront's legacy access logs. Off by default. Without `enable_cloudfront` it creates nothing, and the plan warns (`Check block assertion failed`, a warning that does not stop the plan); requests made straight to the Function URL do not go through CloudFront and are not in these logs.

The deploying role also needs, roughly (the list below is approximate, worked out by hand rather than from a policy simulator; add what an apply is refused), in us-east-1, to manage the bucket (`s3:CreateBucket`, `s3:DeleteBucket`, `s3:PutBucketPolicy`, `s3:PutBucketPublicAccessBlock`, `s3:PutEncryptionConfiguration`, `s3:PutLifecycleConfiguration`, `s3:PutBucketTagging` and the matching `s3:Get*` and `s3:List*` reads) and the deliveries (`logs:PutDeliverySource`, `logs:PutDeliveryDestination`, `logs:CreateDelivery`, `logs:UpdateDeliveryConfiguration`, their `logs:Get*`, `logs:Describe*` and `logs:Delete*` counterparts, `logs:TagResource`, `logs:ListTagsForResource`), plus `cloudfront:AllowVendedLogDeliveryForResource` on the distribution.

Cost: S3 storage for the logs, and possibly a delivery charge. AWS's pages differ on that: CloudFront's documentation says standard logging to S3 has no extra charge, while CloudWatch's pricing lists a per GB charge for vended logs delivered to S3. Either way an admin tool's traffic makes few logs; check the current pricing pages, or the bill after a month, if it matters.

Turning logging off again removes the deliveries, but Terraform cannot delete a bucket that still holds logs, and the module deliberately does not set `force_destroy`, so an apply cannot delete logs by accident. Empty the bucket first (`aws s3 rm s3://<bucket> --recursive`), or remove it from the state with `terraform state rm` to keep it. The same goes for `make destroy` with logging on.

### The WAF

With `enable_cloudfront` on, set `"enable_waf": true` to attach an AWS WAF web ACL, `<prefix>-rudolph-web`, to the distribution. It is created in us-east-1 through the `aws.us_east_1` provider, as CloudFront requires, allows everything by default (the app does its own sign-in) and has two rules. Without `enable_cloudfront` it creates nothing, and the plan warns, as for the access logs.

The rules:

| Rule | Blocks |
|---|---|
| `aws-ip-reputation` | addresses on AWS's managed IP reputation rule group (`AWSManagedRulesAmazonIpReputationList`) that AWS's threat intelligence lists as malicious, such as bots and scanners. The group's own actions apply (`override_action { none {} }`), and AWS ships its `AWSManagedIPDDoSList` rule, addresses seen in DDoS attacks, with action count: those addresses are only counted in the metrics and sampled requests, not blocked. Blocking them as well would need a `rule_action_override`, which this module does not set. |
| `rate-limit-per-ip` | one IP address making more than `waf_rate_limit` requests in any 5 minutes, until its rate falls back under the limit. |

`waf_rate_limit` defaults to `1000`, about 3 requests a second sustained. Every request through CloudFront counts, including the cached static files, so a page view is a few requests; an admin clicking quickly makes perhaps 50 to 100 in 5 minutes, and a small team signed in from behind one office NAT, which shares one address, stays well under the limit, while a scripted flood or a crawler goes over it within a minute. Lower it if nobody shares an address; raise it if a larger team shares one. AWS WAF accepts 10 to 2,000,000,000. A blocked request is answered `403` by CloudFront. Both rules and the web ACL send CloudWatch metrics (namespace `AWS/WAFV2`, in us-east-1) and keep sampled requests, visible in the WAF console. The limit counts per IP address: an IPv4 client behind NAT shares it with everyone at that address, while an IPv6 client usually has a whole prefix (a /64 or more) and can rotate addresses within it, getting a fresh allowance with each, so the rate limit slows a casual flood from IPv6 rather than stopping a determined one.

**The WAF covers only traffic through CloudFront.** The Function URL stays directly reachable: anyone who has its address can send requests straight to it and go around the WAF, its rate limit and the access logs. This is deliberate (owner decision): the Function URL's host is random and is not published, and sign-in cannot complete there, because Entra ID only redirects back to `base_url` and the session cookie belongs to that host, so a direct request without a session gets no further than the sign-in redirect, the anonymous static files and `/favicon.ico`; what it does cost is a Lambda invocation each, which the rate limit cannot stop. Closing it needs OAC with `authorization_type = AWS_IAM` (see [CloudFront, the Function URL and cross-origin protection](#cloudfront-the-function-url-and-cross-origin-protection)), which is not part of this module.

The deploying role also needs, approximately (worked out by hand; add what an apply is refused), `wafv2:CreateWebACL`, `wafv2:GetWebACL`, `wafv2:UpdateWebACL`, `wafv2:DeleteWebACL`, `wafv2:ListTagsForResource` and `wafv2:TagResource` in us-east-1, and `cloudfront:UpdateDistribution` (which it has already) to attach it.

Cost: at AWS's list prices when this was written, about 7 US dollars a month (5 for the web ACL and 1 for each rule) plus 0.60 US dollars per million requests, and the IP reputation group carries no charge of its own. Prices change; check the [AWS WAF pricing page](https://aws.amazon.com/waf/pricing/) for current ones.

#### Upgrading: CloudFront access logs, WAF and state locking

This release adds `enable_cloudfront_logging`, `cloudfront_log_retention_days`, `enable_waf` and `waf_rate_limit`, `use_lockfile` in the example's `_backend.tf`, and a committed `.terraform.lock.hcl`. Nothing changes in an existing deployment until you opt in:

1. `make plan`, `make deploy` and `make justdeploy` refuse an existing environment until it has the four new settings (see [Upgrading an existing environment](#upgrading-an-existing-environment)): add the four variables to its `_variables.tf`, the four `<name> = var.<name>` arguments to its `module "rudolph_web"` block, and `"enable_cloudfront_logging": false`, `"cloudfront_log_retention_days": 180`, `"enable_waf": false` and `"waf_rate_limit": 1000` to its `config.auto.tfvars.json`. The plan then changes nothing. Set `enable_cloudfront_logging` or `enable_waf` to `true` to add the log bucket and deliveries or the web ACL; both need `enable_cloudfront`.
2. Add `use_lockfile = true` to the `backend "s3"` block of the environment's `_backend.tf`, give the deploying role the lock object permissions under [State locking](#state-locking), and run `terraform -chdir=deployments/environments/$ENV init -reconfigure` once: Terraform treats a changed backend block as a new backend configuration, and the plain `terraform init` that `make deploy` runs stops until it is reinitialised. The state stays where it is.
3. If the environment does not already lock a newer `hashicorp/aws` 6.x release than the example (compare the `version` lines: `grep -A1 hashicorp/aws deployments/environments/example/.terraform.lock.hcl deployments/environments/$ENV/.terraform.lock.hcl`), copy the example's `.terraform.lock.hcl` into it (`cp deployments/environments/example/.terraform.lock.hcl deployments/environments/$ENV/`), replacing the one `terraform init` wrote there, and run `make tf-init`, which installs the locked release; copy it only if the environment's is not newer, because copying over a newer lock downgrades the provider, which can fail on state written by the newer release. If the environment's is newer, keep it and run `terraform -chdir=deployments/environments/$ENV providers lock -platform=linux_amd64 -platform=darwin_arm64 -platform=darwin_amd64` there to add the other platforms' hashes.

---

## Create the secrets

Neither secret is a Lambda environment variable, and neither passes through Terraform. The function
is given two parameter *names* and reads the values at cold start with its own role, caching them
for the life of the execution environment.

The parameter names default to `/<prefix>/rudolph-web/client-secret` and
`/<prefix>/rudolph-web/cookie-key`.

### The cookie key

32 random bytes, base64. It encrypts the session cookie (AES-256-GCM) and, through HKDF, derives the
key that signs pagination cursors:

```sh
openssl rand -base64 32
```

### Writing both parameters

```sh
PREFIX=prod
REGION=us-east-1

aws ssm put-parameter --region "$REGION" \
  --name "/$PREFIX/rudolph-web/cookie-key" \
  --type SecureString \
  --value "$(openssl rand -base64 32)"

aws ssm put-parameter --region "$REGION" \
  --name "/$PREFIX/rudolph-web/client-secret" \
  --type SecureString \
  --value "$(cat)"   # paste the Entra client secret, then press ctrl-D
```

Reading the secret from stdin keeps it out of your shell history and out of `ps`.

They are encrypted with the AWS managed `alias/aws/ssm` key. To use your own key, pass
`--key-id <arn>` here and set `ssm_kms_key_arn` in `config.auto.tfvars.json` so the role is granted
`kms:Decrypt` on it.

**Alternative:** set `create_ssm_parameters = true` and Terraform creates both parameters with a
placeholder value, then ignores every later change to it. Use it to bootstrap a fresh account in one
apply; run the two `put-parameter --overwrite` commands afterwards. The app refuses to start while
the placeholder is in place, since it is not valid base64 of 32 bytes.

---

## First deploy

```sh
export ENV=prod
make deploy
```

`make deploy` runs the tests, builds `bootstrap` for linux/arm64, zips it, runs `terraform init` and
then `terraform apply`.

### Without CloudFront: two applies

The app has to know the origin users visit — Entra redirects back to it, and it is the origin the
app trusts for cross-origin protection — but the Function URL only exists after the first apply. So:

1. `make deploy` with `base_url` empty. The apply prints:

   ```
   function_url = "https://abc123def456.lambda-url.us-east-1.on.aws/"
   ```

2. Put that into `config.auto.tfvars.json` **without the trailing slash**:

   ```json
   "base_url": "https://abc123def456.lambda-url.us-east-1.on.aws"
   ```

3. Register `https://abc123def456.lambda-url.us-east-1.on.aws/auth/callback` as a redirect URI on
   the app registration.

4. `make deploy` again. The `redirect_url` output is the exact value you registered.

Until step 4 the function starts with no redirect URL and logs `config: ... is required`; every
request returns a 500. That is the only window where that happens.

### With CloudFront and a custom domain: one apply

```json
"enable_cloudfront": true,
"domain_name": "rudolph-web.example.com",
"route53_zone_name": "example.com",
"use_existing_route53_zone": true
```

`base_url` then defaults to `https://rudolph-web.example.com`, so register
`https://rudolph-web.example.com/auth/callback` with Entra before deploying. The apply requests the
certificate, writes the DNS validation record, waits for validation and creates the distribution;
allow 5–15 minutes. If DNS is managed outside Route 53, leave `route53_zone_name` empty, pass an
already validated us-east-1 certificate in `acm_certificate_arn`, and point your own CNAME at the
`cloudfront_domain_name` output.

### Check it

Open the `url` output. You should be redirected to Entra, sign in, and land on the machines page —
or on a "403 Forbidden" page naming the missing role, with Sign out, if your account has neither role.

Then check the top lists. **Top blocked** and **Top allowed** should show a list generated within the last hour or so, without a stale warning; "not been computed yet" means Rudolph's ranker has not run since it was deployed. On **Top unknown**, choose blocked, then allowed, and press **Show**: each should show a list, or "not been computed yet" until the upgraded ranker's first run. Rows with "now has a global rule" should name a global rule that exists on **Rules**. As an admin with editing on, follow one row's **Add a rule** link and check the page offers a form for each identifier the row shows, without saving anything.

---

## What gets created

| Resource | Notes |
|---|---|
| `aws_lambda_function` | `<prefix>_rudolph_web`, arm64, `provided.al2023`, 256 MB, 10 s |
| `aws_lambda_function_url` | `authorization_type = NONE`; the app authenticates its own users |
| `aws_cloudwatch_log_group` | `/aws/lambda/<prefix>_rudolph_web`, retention `log_retention_in_days` |
| `aws_iam_role` + inline policy | see below |
| `aws_ssm_parameter` ×2 | only with `create_ssm_parameters = true` |
| `aws_cloudfront_distribution` | only with `enable_cloudfront = true` |
| `aws_cloudfront_origin_request_policy` | what CloudFront forwards to the function |
| `aws_acm_certificate` (+ validation) | us-east-1, only when a custom domain needs one |
| `aws_route53_record` | validation record and the A/AAAA aliases |
| `aws_budgets_budget` | `<prefix>_rudolph_web_monthly`, only with `monthly_budget_usd` above 0 |
| `aws_cloudwatch_metric_alarm` ×3 | `<prefix>_rudolph_web_errors`, `_throttles` and `_duration` on the function; see [Alarms](#alarms) |
| `aws_s3_bucket` (+ ownership controls, public access block, encryption, lifecycle, policy) | `<prefix>-rudolph-web-cf-logs-<account ID>` in us-east-1 for CloudFront's access logs, only with `enable_cloudfront` and `enable_cloudfront_logging`; see [CloudFront access logs](#cloudfront-access-logs) |
| `aws_cloudwatch_log_delivery_source`, `aws_cloudwatch_log_delivery_destination`, `aws_cloudwatch_log_delivery` | CloudFront standard logging v2 from the distribution to that bucket, in us-east-1, with the bucket |
| `aws_wafv2_web_acl` | `<prefix>-rudolph-web`, CLOUDFRONT scope in us-east-1, attached to the distribution, only with `enable_cloudfront` and `enable_waf`; see [The WAF](#the-waf) |

### The role

Four to ten statements, no AWS managed policies and no wildcard resources. With the defaults there are six: the four below that are always present, plus `WriteRudolphRules` and `AppendRudolphAudit`, because editing is on by default.

| Statement | Actions | Resources |
|---|---|---|
| `WriteOwnLogs` | `logs:CreateLogStream`, `logs:PutLogEvents` | its own log group only |
| `ReadSecrets` | `ssm:GetParameter` | the two parameter ARNs |
| `DecryptSecrets` | `kms:Decrypt` | the SSM key, conditioned on `kms:ViaService = ssm.<region>.amazonaws.com` |
| `ReadRudolphStore` | `dynamodb:BatchGetItem`, `dynamodb:GetItem`, `dynamodb:Query` | the table and `<table>/index/*` |
| `ReadRudolphEvents` | `dynamodb:GetItem`, `dynamodb:Query` | the events table and `<events table>/index/*`; only with `events_dynamodb_table_name` set |

With `dynamodb_kms_key_arn` set there is one more, `kms:Decrypt` conditioned on the DynamoDB service. With `enable_editing` there are two more, `WriteRudolphRules` and `AppendRudolphAudit`, with `fleet_function_name` set as well a third, `RunRudolphFleetJob` (`lambda:InvokeFunction` on Rudolph's fleet function alone), and with `ranker_function_name` set as well a fourth, `RunRudolphRanker` (the same on Rudolph's ranker function alone), all described under [Editing](#editing); without `enable_editing` the role has no write action of any kind and can invoke nothing. There is deliberately no `dynamodb:Scan`: every list in the app is bounded: the execution and file access lists may make up to five bounded Queries per page to refill it, every other list one (a group's members page adds one BatchGetItem of at most 100 keys). `ReadRudolphStore` exists whether or not editing is on and is not limited by partition, because `/admin/audit` reads the audit trail (`Audit#<UTC day>`) with it either way.

Terraform creates the log group itself, so Lambda cannot create one without retention, and the
function does not need `logs:CreateLogGroup`.

### CloudFront, the Function URL and cross-origin protection

Worth knowing before you change any of it:

* **Caching is off for everything except `/static/*`.** Pages are rendered for the signed-in user and carry `Cache-Control: no-store`; only the embedded static files (the stylesheet and the favicons) are cacheable. Pages link each as `/static/<name>.<hash>.<ext>`, such as `/static/style.<hash>.css`, where the hash is taken from its content, and that URL is cached for a year (`immutable`). A deploy that changes a file changes its URL, so it shows at once and needs no CloudFront invalidation; a query string would not work, because the CachingOptimized policy leaves it out of the cache key. The plain names, such as `/static/style.css`, still work but are sent with `Cache-Control: no-cache`. `/favicon.ico`, which browsers request on their own, is answered by the app with the PNG icon, without a session; it is outside `/static/*`, so it goes through the default behaviour uncached, which costs one small Lambda request per browser revalidation.
* **Cookies and query strings are forwarded in full.** The session lives in a cookie, and the OIDC
  callback and the pagination cursors are query parameters.
* **Only `Content-Type`, `Origin` and `Sec-Fetch-Site` are forwarded.** Go's
  `http.CrossOriginProtection` uses `Sec-Fetch-Site` and `Origin` to decide whether an unsafe request
  is cross-origin, and the editing forms need `Content-Type`. Nothing else the browser sends is read by
  the app. CloudFront allows at most 10 headers in an origin request policy and refuses
  `Authorization` in one at all (the app authenticates with its session cookie, not that header).
* **The viewer's `Host` header is *not* forwarded.** A Lambda Function URL only answers requests
  addressed to its own domain; this is why AWS publishes a managed policy called
  *AllViewerExceptHostHeader* for exactly this kind of origin. The function therefore sees
  `<id>.lambda-url.<region>.on.aws` as its host, while the browser sends
  `Origin: https://rudolph-web.example.com` — which, compared against the host, would look
  cross-origin and be rejected with 403.

  That is why the app registers the origin of `RUDOLPH_WEB_REDIRECT_URL` as a trusted origin. It
  follows that **`base_url` must be the host users actually visit**. If you point a second hostname
  at the same distribution, sign-in through it will fail the cross-origin check on `POST
  /auth/logout` and on any future write route.

  The Function URL stays publicly reachable when CloudFront is in front of it. Restricting that
  needs OAC with `authorization_type = AWS_IAM`, which changes how the app is invoked, and is not
  part of this module. Requests sent directly to it therefore bypass the WAF and the access logs; see [The WAF](#the-waf).

---

## Editing

Editing is on unless you set `enable_editing` to `false` (in `config.auto.tfvars.json`). Only people with the `Rudolph.Admin` app role see the forms; viewers get the same read-only pages as before. Admins can, from the pages:

* add a global rule (type, identifier, policy, custom message, description) on **Rules**, and remove any global rule with its **Remove rule** button;
* add a rule for one Mac (with an expiry from 1 hour to 90 days, in minutes, hours, days or weeks such as `90m`, `2h`, `3d` or `1w`, or `never`; the box starts filled in with `24h`, and a blank box is refused) and remove its rules, on the Mac's page;
* change a rule with the form in its row's **Change** fold. What `rudolph rule update` changes, it changes as the CLI does: the policy (changing the policy of a CEL rule drops its expression), the custom message, custom URL, event detail button label and notification app name (emptied to clear them), and a machine rule's expiry (left blank it is kept; a duration from 1 hour to 90 days counts from now; `never` makes the rule permanent). Everything else of the rule is kept, collection of allowed executions included. A machine rule that has expired, or is being removed, is refused: add it again;
* change, with the same form, what the CLI cannot: a rule's description, the CEL policy and a CEL expression, and every one of these fields on a group rule. Every edit, a description, a CEL expression and a group rule's included, is a single write recorded as one `rule.update`: its summary is the CLI's (`policy was …`, `rule options changed`, `expires …`) with `CEL expression changed` and `description changed` for what the CLI has no words for. The rule stays in force throughout, and if the write fails the page says the change could not be saved, the rule is as it was and nothing is recorded. A group rule moved to a policy that does not allow (anything but ALLOWLIST and ALLOWLIST_COMPILER) stops collecting its allowed executions, since Rudolph flags only allowing group rules, and the summary ends `collect allowed events false`;
* move a Mac's rules to another Mac, for when its user changes computers, on the old Mac's page: enter the new Mac's serial number or machine ID (any case). Every rule in force is copied as stored (policy, messages, CEL expression, description, expiry and collection of allowed executions) and recorded as `rule.add` on the new Mac, then, unless **also remove them from this Mac** is unticked, removed from the old Mac as `rudolph rule remove` does (`rule.remove`). Expired rules and rules being removed stay behind, and a rule the new Mac already has exactly as stored on the old one (same policy, expiry, custom message, custom URL, CEL expression, notification app name and event detail button label) is left as it is; a description or collection setting of its own does not count as a difference. The move is refused before anything is written when the new Mac is the same Mac or is not found, the old Mac has no rules in force (or more than 50: use the CLI), or the new Mac has a rule for the same identifier that differs in any of those, which the page names with what differs. The limit of 50 keeps a move, which writes each rule and its audit entries one after another, well inside the function's default 10-second timeout. If a write fails part-way, the error page says how many rules were copied and how many removed before it stopped; moving again is safe and finishes the job, since the rules already copied are now exactly as on the old Mac and are skipped. The check for differing rules happens before the writes, not with them: a rule added to the new Mac for the same identifier in the moment between the two (by the CLI or another admin) is overwritten by the old Mac's copy, and only the audit trail shows both changes;
* set a temporary client mode for a Mac (monitor, lockdown or standalone, for `1m` to `30d`) and end it now, on the Mac's page;
* collect the allowed executions of an allowing global, machine or group rule (ALLOWLIST or ALLOWLIST_COMPILER, in force; the rules of the Macs in no group included) with its **Collect allowed executions** button, and stop with **Stop collecting**, as `rudolph rule update ... --collect-allowed-events=true|false` does. Rudolph then stores the executions the rule allows, from Macs that upload allowed executions (`EnableAllEventUpload`): the rules page and each group's page say so when the global configuration does not turn that on. A collecting rule is marked "collecting allowed executions" for everyone. Blocking rules have no button, since blocked executions are always stored. A group rule's executions are stored for the Macs of that group, as Rudolph's `docs/groups.md` ("Collecting what a group rule allows") describes; flagging it does not move the group's `RulesVersion`, since Santa never sees the flag, and adding the rule again ends its collection, as with the CLI;
* add a global rule for a binary no rule decided, from **Top unknown**: each row without a global rule has an **Add a rule** link to a page with one pre-filled form per identifier the binary has (signing ID, then team ID, then binary), with the policy set to ALLOWLIST. Check the type and policy before adding; the forms post like the one on **Rules**;
* add a global rule from an execution on **Events**: each row with an identifier a rule can take (signing ID, team ID or SHA-256) has the same **Add a rule** link. The top blocked and top allowed lists have no such link;
* add and remove the rules of a device group, or of the Macs in no group, on the group's page;
* add a CEL rule from any of those add-rule forms: choose the CEL policy and put the expression in the **CEL expression** box, which is used with that policy only (an expression with any other policy, or the CEL policy without one, is refused with 400). The expression is trimmed and checked as Santa 2026.8 compiles it with CEL v1, the version Santa uses for rules from a sync v1 server such as Rudolph: an expression Santa could not compile, one using what only Workshop (North Pole Security's commercial sync server) has through CEL v2 (`ancestors`, `fds`, `target.entitlements`, `REQUIRE_TOUCHID`, `REQUIRE_TOUCHID_ONLY`, `SEATBELT`, `AUDIT`, the `FD_TYPE_*` values, `today()`, `now()`, `days()`, `weekdays()`, `policy_for_range()`, `kill_on_expiry()` and the TouchID cooldown functions), or one that does not return true/false or a policy, is refused with 400 and Santa's reason, and nothing is written. **CEL rules** (`/rules/cel`, linked from the forms and the rules page, open to viewers) explains the variables, what needs Workshop and caching, lists examples, and tries an expression on a sample execution without saving anything. A try that gives no policy says whether the sample could not be read, Santa could not compile the expression (the place is shown under the error) or the expression compiled and failed on that sample; each example's **Try it** fills in a sample execution it blocks; and admins get links from a tried expression and from the examples to the add-rule forms, where the expression is pasted. The check is cel-go's, configured to match Santa: cel-go's standard library was not compared with cel-cpp 0.15.0's overload by overload, so a rare expression may pass here and still fail to compile on a Mac (Santa then logs it and skips the rule); and whether the try form calls a result cached is decided from the expression alone, while Santa decides on each run from what the evaluation actually read;
* create a device group (name, description, and whether Macs that report it are members, ticked by default) on **Groups**, as `rudolph group create` does; names are stored as the CLI stores them, trimmed and in lower case, and at most 64 groups can be registered;
* change a group's description and whether Macs that report it are members, and delete it, on the group's page, as `rudolph group update` and `rudolph group delete` do. A group with rules is deleted only with **also delete its rules** ticked (the CLI's `--force`), and its member Macs lose its rules at their next sync. The Macs in no group have neither form;
* set or remove a group's client mode and its file access override (`OverrideFileAccessAction`: NONE, AUDIT_ONLY or DISABLE) with the **Change settings** form folded on the group's page, the Macs in no group included, as `rudolph config update --group <name>` and `--ungrouped` do with `-c`, `--override-file-access-action` and `--inherit`. A Mac without a file access override of its own gets the most relaxed override of its groups (DISABLE, then AUDIT_ONLY, then NONE; between equal ones the group whose name sorts first), ahead of the global one, so one group can be put back to audit-only while the fleet enforces, or held at NONE while the fleet audits. A form that changes both settings is one registry update (Rudolph's `groups.ChangeSettings`) and one `config.update` audit entry, such as `ClientMode=MONITOR, OverrideFileAccessAction=DISABLE`, exactly as one CLI command is; a setting chosen as **not set** is removed and recorded as `ClientMode inherited` or `OverrideFileAccessAction inherited`. Only the client mode needs its name typed to confirm. The first setting given to the Macs in no group registers `rudolph:ungrouped`, as the CLI does;
* on a Mac's page, assign it a registered group and remove a group assigned to it (`rudolph group add` and `rudolph group remove`; groups the Mac reports are not affected), and, for each name Santa reports for it that is not a group yet, make that name a group with one **Make this a group** button (it counts the Macs that report it as members);
* change a Mac's own configuration with the **Change settings** form folded below its Configuration table, as `rudolph config update --machine` does: a value typed there becomes the Mac's own, even if it equals the global one, and ticking **inherit** removes the Mac's own value so it follows the global configuration again (`--inherit`). Below it, **Request a clean sync** makes the Mac's next sync a clean sync, once, and **Cancel the clean sync request** withdraws it (`--clean-sync`, `--clean-sync=false`);
* change the global configuration on **Settings** (`/admin/config`), as `rudolph config update --global` does. Settings cannot be inherited there, and clean syncs are requested per Mac;
* set the minimum Santa version on **Settings** (`/admin/config`), as `rudolph fleet min-santa-version` does: a release, `off`, or back to the default (see [The minimum Santa version](#the-minimum-santa-version));
* set and end the fleet job's holiday mode on **Fleet** (`/fleet`), as `rudolph fleet holiday --stale-days <days> --until <YYYY-MM-DD>` and `--end` do: over a holiday Macs are simply off, so the stale threshold is raised (1 to 365 days, at least the normal threshold) until the end of a UTC date, today or later and at most 366 days ahead, after which the normal threshold applies again by itself. Rudolph's own package checks and stores it, so the page refuses what the CLI refuses, with its message. The fleet job uses the setting from its next run; the page shows both the stored setting and what the last run used. The normal threshold itself is not changed from the web view;
* start Rudolph's fleet job with **Run the fleet job now** on **Admin** (`/admin`), when the deployment sets `fleet_function_name`, instead of waiting for its daily run: for instance after changing the stale threshold, a group or a client mode. At most once every 15 minutes, and not within 15 minutes of the job's last run; **Fleet** links there. See [Running the fleet job from the web view](#running-the-fleet-job-from-the-web-view);
* start Rudolph's ranker with **Run the ranker now** on **Admin** (`/admin`), when the deployment sets `ranker_function_name`, instead of waiting for its next scheduled run: for instance after adding a global rule for an unknown binary, so the top unknown list names it. At most once every 15 minutes, and not within 15 minutes of the ranker's last run, whatever the fleet job is doing; the top-list pages link there. See [Running the ranker from the web view](#running-the-ranker-from-the-web-view);
* add ready Macs to a Lockdown group, on a list of Ready Macs (**Fleet**, **Lockdown readiness**, then a Ready count: the fleet's list or a group's): tick Macs, choose a group that has a LOCKDOWN or STANDALONE client mode, and each ticked Mac is assigned that group as `rudolph group add` does (`group.add` on each Mac in the audit trail), then gets the group's mode at its next sync. Before anything is written the store checks that at most 50 Macs were ticked, that the list's snapshot is the fleet job's latest run (generated at most 26 hours ago, else **409 Conflict**: reload the list), that the group is registered, is not the group of Macs in no group and has a LOCKDOWN or STANDALONE mode (so locking is still confirmed where the group's mode is set), and that every ticked Mac is Ready in that snapshot's list of the fleet (one point read each). If it fails part-way, the page says how many Macs were added; adding the rest again is safe. A Mac may have run something unknown since the run, so watch its events for its first days in Lockdown; a temporary MONITOR mode on the Mac's page is the way back for one Mac.

Rules change rarely, so on **Rules**, a Mac's page and a group's page the rules table comes first: each rule's buttons sit in a closed **Change** fold in its row, and the folded add-rule form (and, on a Mac's page, the folded form to move its rules) follows the table. The pre-filled add-rule page `/admin/rules/new` shows its forms open.

The pages' copy-and-paste Rudolph CLI commands are shown only when editing is off. With editing on, no page shows the folded **Commands** or the **Rudolph CLI** column, to admins or to viewers: the forms make those changes, and a table is one column narrower.

A rule's edit form carries a fingerprint of the rule as the page showed it. Saved after someone else changed the rule (with the CLI or the web view), it answers 409 and writes nothing: reload the page and make the change again. Saved with nothing changed, it writes and records nothing. A field left as shown keeps its stored value exactly; a changed one is trimmed, as on the add form.

Only the settings changed on the form are saved: each input carries what it showed when the page was loaded, a setting left as shown, or left blank while it is not set, is not written, and saving a form unchanged writes and records nothing. So a form loaded before someone else (another admin, or the CLI) changed a setting does not put that setting back. A setting changed on the form whose stored value has changed since the page was loaded is refused with **409 Conflict** ("changed since this page was loaded; reload it") and nothing is written; reload the page and make the change again. The stored configuration is read strongly consistent for this check, which needs no IAM beyond the `GetItem` and `Query` already granted. Changing a client mode to anything but MONITOR is saved only when the new mode's name is typed in the confirmation box: on a Mac's page it blocks unknown binaries on that Mac, and on the global form it moves every Mac without its own client mode, which is what the CLI's `--confirm-global-lockdown` guards. Ticking **inherit** for a Mac's client mode moves it to the global mode, so when that is not MONITOR it too needs the global mode's name typed in the box. Warm Rudolph Lambdas cache the global configuration for up to a minute, so Macs that sync within that minute may still get the old settings. URLs are shown as scheme, host and path only, as anywhere else in the view: leaving one as shown keeps the stored URL, and typing a new one replaces it whole. Santa compiles path regexes with ICU and silently ignores one it cannot compile, so a path regex is saved only when Go's RE2 or `github.com/dlclark/regexp2`, a backtracking engine close to ICU (lookahead, lookbehind, backreferences, atomic groups), compiles it; otherwise the form answers 400 naming the setting. For ICU syntax neither knows, such as possessive quantifiers, tick **Save path regexes unchecked** (as the CLI's `--skip-regex-validation`); it skips only the regex check. USB settings are not shown or changed; use the CLI.

Macs get each change at their next sync. Rules and temporary modes for a Mac go under its machine ID exactly as Rudolph stores it: like the CLI, the web view looks the ID up as given, in upper case and in lower case (sensor data first, then a machine configuration, then machine rules). A machine Rudolph has nothing for answers 404 rather than getting a rule no Mac would ever read. The shortest temporary mode, `1m`, gets a few seconds' allowance for the time the request takes before Rudolph checks its one-minute minimum. Removing asks nothing more than the clearly labelled button: the forms are plain HTML, since the only script the CSP allows is the one that shows times in the viewer's zone. Viewers never see the forms and get 403 from the write routes; every write is a same-origin POST (`http.CrossOriginProtection`). Without editing the forms are not shown and the write routes do not exist (404 for a signed-in admin; `/admin/audit` and `/admin/config` stay, see [The audit trail](#the-audit-trail); signed out they get the same 401 as every other path, so nobody can tell from outside whether editing is on).

### What it changes

Every write goes through Rudolph's own Go packages (`pkg/model/globalrules`, `machinerules`, `groups`, `machineconfiguration`, `eventcollection`, `fleethealth` and `audit`, with Rudolph's `pkg/dynamodb` client), so the web view refuses exactly what the CLI refuses (identifier shapes, policies, machine UUIDs, group names, the group limit, deleting a group with rules, the temporary mode limits, a batch size outside 1 to 500, a full sync interval under 60 seconds, file access actions) and writes the same rows, feed entries included. The web view also refuses, itself and whatever Rudolph version it is built against, new group names with any character that renders as nothing or hides or reorders text: every default-ignorable code point (invisible format characters such as bidi overrides and isolates, zero-width spaces and soft hyphens; variation selectors, the emoji presentation selector U+FE0F included; the combining grapheme joiner, Mongolian free variation selectors, Khmer inherent vowels, tags and reserved code points), line and paragraph separators, and the blank-looking Hangul fillers (U+115F, U+1160, U+3164, U+FFA0) and blank braille pattern (U+2800). Only the zero-width non-joiner and joiner (U+200C, U+200D), which Persian and Indic names need, are allowed. A reported group with such a name is not offered as a new group on a Mac's page. A group registered with one before can still be viewed, assigned, changed, deleted and given rules by its stored name. Invalid input answers 400 with the reason; removing a rule, collecting one, or changing or deleting a group, that does not exist answers 404 (an expired machine rule counts as gone). Saving a group's form unchanged, or turning collection on for a rule that already collects (or off for one that does not), writes and records nothing.

Editing a rule is one write, after a strongly consistent read of the rule. A policy change alone is Rudolph's policy update, as `rudolph rule update` makes it (`globalrules.UpdateGlobalRule`, which also writes the rules feed and keeps the policy index in step, or `machinerules.UpdateMachineRulePolicyUnlessExpired`). Any other change to a global or machine rule (a message field, the description, a CEL expression, an expiry) writes the row again with Rudolph's conditional replace: `globalrules.ReplaceGlobalRule`, one transaction holding the row and its feed entry, or `machinerules.ReplaceMachineRule`, one conditional put. Both keep the row's other attributes, collection included, and neither brings back a rule removed meanwhile. The feed never gets a REMOVE for an edit, so no Mac drops the rule.

A group rule is written again with Rudolph's `groups.ReplaceRule`, so a group edit is one transaction too: it holds the row, the group's new rules version, so member Macs download the change at their next sync, and whatever the collection index needs. The row is written only if it still exists, so a group rule removed meanwhile, with the CLI or the web view, is not brought back: the page answers 404 and nothing is written or recorded. An allowing rule that was collecting keeps its flag and its place in the collection index. A rule moved to a policy that cannot collect loses both in that same transaction, and the entry ends `collect allowed events false`.

`enable_editing` sets `RUDOLPH_WEB_EDITING=true` on the function and adds two statements to its role, a third, `RunRudolphFleetJob`, only when `fleet_function_name` is set as well, and a fourth, `RunRudolphRanker`, only when `ranker_function_name` is:

| Statement | Actions | Resources | Condition |
|---|---|---|---|
| `WriteRudolphRules` | `dynamodb:PutItem`, `dynamodb:UpdateItem`, `dynamodb:DeleteItem`, `dynamodb:BatchWriteItem` | the store table only (no index, not the events table) | `ForAllValues:StringLike` on `dynamodb:LeadingKeys`: `GlobalRules`, `RulesFeed`, `MachineRules#*`, `Machine#*`, `GlobalConfig`, `GroupRules#*`, `GroupRegistry`, `GroupMembers#*`, `EventCollection`, `FleetHealth`; and `Null` on `dynamodb:LeadingKeys`: `false` |
| `AppendRudolphAudit` | `dynamodb:PutItem` only | the store table only | `ForAllValues:StringLike` on `dynamodb:LeadingKeys`: `Audit#*`; `Null` on `dynamodb:LeadingKeys`: `false`; and `ForAllValues:StringNotEquals` on `dynamodb:Attributes`: `ExpiresAfter` |
| `RunRudolphFleetJob` | `lambda:InvokeFunction` only | `arn:aws:lambda:<region>:<account>:function:<fleet_function_name>`: that one function, unqualified, so no version or alias and no wildcard | none; the statement exists only with `enable_editing` and a `fleet_function_name` |
| `RunRudolphRanker` | `lambda:InvokeFunction` only | `arn:aws:lambda:<region>:<account>:function:<ranker_function_name>`: that one function, unqualified, so no version or alias and no wildcard | none; the statement exists only with `enable_editing` and a `ranker_function_name` |

Global rule and group rule changes are `TransactWriteItems` calls, which have no IAM action of their own: DynamoDB checks `PutItem`, `UpdateItem` or `DeleteItem` for each item in them. Deleting a group with its rules removes the rules with `BatchWriteItem` (Rudolph's `groups.DeleteGroup`, 25 at a time), which is an IAM action of its own, limited to the same partitions. The partitions are the ones these writes touch: global rules and their rules feed rows, machine rules, the machine config row (`Machine#<id>`, `SK=Config`) holding a Mac's own settings, clean sync request and temporary mode, the global config row (`GlobalConfig`, `SK=Config`, granted exactly, not as a prefix), a Mac's `Groups` row (`SK=Groups`) holding its assigned groups, and the group's member row (`GroupMembers#<group>`/`<machine id>`) Rudolph writes with it in one transaction, group rules and the group registry, the index of rules whose allowed executions are collected (changed together with the rule row in one transaction when collection is turned on or off, and a replaced or removed rule is taken out of it, as the CLI does), the fleet job's stale threshold item (`FleetHealth`, `SK=Config`, granted exactly, not as a prefix), which holiday mode updates, and the audit trail's day partitions. Audit entries are in a statement of their own with `PutItem` only (see the note on audit entries below). Each `ForAllValues` condition on `dynamodb:LeadingKeys` has a `Null` check beside it, because `ForAllValues` is true for a request that carries no leading key at all.

IAM cannot restrict a write by sort key: `dynamodb:LeadingKeys` matches the partition key only. So `Machine#*`, which configuration changes and the temporary mode need for a Mac's config row (`SK=Config`), also lets the role write that Mac's sensor data (`SK=Current`), sync state (`SK=SyncState`) and reported groups. The code writes only the config row and the `Groups` row's assigned groups; the grant is broader than the code. Nothing else of the table can be written. With `dynamodb_kms_key_arn` set, the existing `kms:Decrypt` grant is also what writes need.

- **Audit entries.** `AppendRudolphAudit` grants `PutItem` only: no `UpdateItem` or `DeleteItem`. A `PutItem` can still replace an existing entry with the same key, and what prevents that is Rudolph's conditional put (`attribute_not_exists(PK)` in `pkg/model/audit`), which the code always uses, not IAM, which cannot express "create only" for `PutItem`. What IAM does stop is a replacement that sets an expiry: Rudolph's audit entries never carry `ExpiresAfter`, and the store table's TTL deletes items whose `ExpiresAfter` has passed, so the statement refuses any `PutItem` naming that attribute (`ForAllValues:StringNotEquals` on `dynamodb:Attributes`). A request that does not name it passes, so genuine audit writes are unaffected; this is per the AWS documentation and still needs confirming on real AWS. Against a replaced entry, the backstop is the store table's point-in-time recovery, which Rudolph's Terraform turns on.
- **Groups.** `GroupRegistry` and the Macs' `Groups` rows (under `Machine#*`) let the role create and delete groups and change which groups a Mac belongs to, which changes the rules that Mac receives. This is the broadest effect the role can have, and the web view uses all of it: admins create, change and delete groups and assign them to Macs from the pages, as the CLI's `rudolph group` commands do. Deleting a group with its rules cannot be undone from the web view, and assigning a group whose rules grant privilege gives the Mac that privilege at its next sync.
- **Group client modes.** `GroupRegistry` also lets the role set a group's client mode, which every member Mac without a temporary or its own mode gets ahead of the global one (the strictest of its groups' wins): a group LOCKDOWN blocks unknown binaries on all of them. The web view asks for LOCKDOWN and STANDALONE to be typed before saving, as the CLI's `--confirm-group-lockdown` does.
- **Group file access overrides.** `GroupRegistry` also lets the role set a group's file access override, which every member Mac without its own gets ahead of the global one (the most relaxed of its groups' wins): a group DISABLE switches Santa's file access policies off on all of them, and AUDIT_ONLY stops them denying anything. The web view asks for no confirmation, as the CLI asks for none; the change is in the audit trail.
- **Fleet holiday mode and the minimum Santa version.** `FleetHealth` lets the role change the item the fleet job reads its stale threshold and its minimum Santa version from. The web view writes only the holiday's days and last day and the `MinSantaVersion` attribute, through Rudolph's `pkg/model/fleethealth`; a minimum changes which Macs are marked "update needed" and listed under Version, and changes no Mac; a holiday hides Macs from the Not syncing list for as long as it lasts, at most 366 days, and changes no Mac. The job's own rows (`FleetPointer`, `FleetSnapshot#*`) are in the events table, which the role only reads, so the web view cannot change what the lists say. Adding ready Macs to a Lockdown group needs no grant of its own: it is the group assignment described under Groups, made for up to 50 Macs at once.
- **Running the fleet job.** `RunRudolphFleetJob` lets the role invoke Rudolph's fleet function and no other. The function takes no input, so an invocation can only rebuild the fleet lists once more, at the cost of one run; it changes no Mac, rule or setting. The web view invokes it asynchronously, at most once every 15 minutes, and records each start as `fleet.run`. Its guard is one more item under `FleetHealth`, `SK=RunRequested`, which `WriteRudolphRules` already covers and the fleet job never reads (it reads `FleetHealth` / `Config` by key). IAM does not limit how often the role may invoke the function; the guard is the app's.
- **Running the ranker.** `RunRudolphRanker` lets the role invoke Rudolph's ranker function and no other, in a statement of its own, so each Lambda statement names exactly one function and either can be granted alone. The ranker takes no input either, so an invocation can only rebuild the top lists once more, at the cost of one run; it changes no Mac, rule or setting. The web view invokes it asynchronously, at most once every 15 minutes, and records each start as `ranker.run`. Its guard is one more item under `FleetHealth`, `SK=RankerRunRequested`, which `WriteRudolphRules` already covers and Rudolph never reads, plus one `GetItem` of a top-list pointer in the events table, which `ReadRudolphEvents` already covers. Neither needs a new DynamoDB grant.
- **Global configuration.** `GlobalConfig` lets the role change the settings every Mac without its own gets, including the client mode: a global LOCKDOWN blocks unknown binaries across the fleet, except on Macs whose groups set a client mode. The web view asks for the mode's name to be typed before saving anything but MONITOR, and passes Rudolph's lockdown confirmation only then; IAM cannot tell the modes apart.
- **Page links.** Cursors are signed with a key derived from the cookie key; they do not expire and are not tied to a session. Rolling the cookie key invalidates them all, as it signs everyone out.

Since editing is on by default, who can change rules comes down to who holds `Rudolph.Admin`: assign it only to the people who may change rules (see [the app registration](#the-entra-id-app-registration)).

Role changes take effect at the next sign-in. A session keeps the roles it was signed in with until it expires, `session_ttl` later (default one hour), and the app does not ask Entra again before then. So removing someone's `Rudolph.Admin` assignment stops their edits only when their session ends: wait up to `session_ttl`, or, to cut every session off now, [roll the cookie key](#the-cookie-key-1), which signs everyone out.

To keep the view read-only, set `enable_editing` to `false` and deploy: the editing statements, `RunRudolphFleetJob` and `RunRudolphRanker` included, and the forms go away together, and the role has no write action of any kind.

### The minimum Santa version

`/admin/config` has a **Minimum Santa version** section below the global settings. Admins see it whether or not editing is on: the value in force, whether it is stored ("set here") or Rudolph's default, and, with editing off, the `rudolph fleet min-santa-version` commands that turn the check off and return to the default. Viewers cannot open the page; `/fleet` shows them the value in force.

With editing on, the section is also where the minimum is changed:

- **Preview, then Save.** Type a release such as `2026.10`, or `off`, and press **Preview**. The page checks the value with Rudolph's own rule (`fleethealth.ValidateMinSantaVersion`) and refuses what the CLI refuses, with its message. It then counts how many Macs would be marked "update needed" at that value and how many are marked at the value in force, shows the CLI command for the change, and offers **Save**. A preview writes nothing.
- **The preview is bounded.** It walks the machine list, the same sensor data `/machines` reads, 100 Macs a Query, over at most 5,000 Macs (50 Queries) inside the one request. On a larger fleet the counts are of the first 5,000 Macs and the page says so. It runs once per **Preview** click, never while typing, and only for admins with editing on. A Mac whose version cannot be read is counted among the Macs but never as below.
- **Off and default.** One button turns the check off (no Mac is marked or listed under Version), another removes the stored value so that Rudolph's default applies again.
- **Audited as the CLI's.** Each change is recorded as `fleet.min-santa-version` on `fleet`, with the summary `rudolph fleet min-santa-version` writes and `web:<you>` as the actor. Returning to the default when nothing is stored changes and records nothing.

The comparison is the fleet job's, through Rudolph's own parser: by year and month only, so a patch release such as `2026.10.1` marks the same Macs as `2026.10`.

When each place follows a change: the machine pages cache the setting for 60 seconds, so they follow a change made with the CLI within a minute, and one made on `/admin/config` at once (the save drops the cached value in the function that handled it; another warm function follows within the minute). `/fleet` reads the setting on every view. The fleet job's Version list follows at the job's next run; with `fleet_function_name` set the section links to **Run the fleet job now**.

### Running the fleet job from the web view

Rudolph's fleet job runs once a day, so a change that alters the fleet lists (a new stale threshold or holiday, a group's client mode, Macs added to a group) shows on **Fleet** only after the next run. Set `fleet_function_name` to the name of Rudolph's fleet Lambda, `<rudolph prefix>_rudolph_fleet` (for example `production_rudolph_fleet`; Rudolph's Terraform names it `${var.prefix}_rudolph_fleet`), and admins get a **Run the fleet job now** button on **Admin** (`/admin`). The button was on `/fleet` in the release that added it; it moved beside **Run the ranker now**, and `/fleet` now links admins to it.

- **The variable.** `fleet_function_name` is a Lambda function name (letters, digits, `-` and `_`, at most 64), not an ARN; Terraform refuses anything else. It defaults to `""`: no button, no route and no grant. The module builds the function's ARN from it with this deployment's `region` and `aws_account_id`, so Rudolph must be deployed in the same account and region as rudolph-web; if it is not, leave the variable empty and run the job by hand as Rudolph's `docs/fleet-health.md` describes.
- **The environment variable.** The module sets `RUDOLPH_WEB_FLEET_FUNCTION` from it, and leaves it empty when `enable_editing` is `false`. The app refuses to start with `RUDOLPH_WEB_FLEET_FUNCTION` set and `RUDOLPH_WEB_EDITING` not `true`, naming both, so a deployment never believes the button is there when it is not.
- **What a click does.** `POST /admin/fleet/run` (admins only, same-origin only, and the route exists only with editing on and a function name) asks Lambda for one asynchronous run of that function (`Invoke` with `InvocationType` `Event`, no qualifier) and returns at once: a run takes from seconds to a few minutes, up to the function's 15-minute timeout, far longer than a web request. The admin page then says "Started: the fleet lists update in a few minutes."; reload **Fleet** to see the new "Generated" time. The start is recorded in the audit trail as `fleet.run` on `fleet`. The web view does not learn whether the run succeeded: a run that fails leaves the lists as they were, and its error is in the fleet function's log. Rudolph's function retries no failed asynchronous run (`maximum_retry_attempts = 0`).
- **How often.** A click is refused with 409 Conflict, saying how many minutes to wait, while the last request or the current fleet snapshot is less than 15 minutes old. The ranker's requests and lists do not count: its guard is separate. Fifteen minutes is the fleet function's timeout, so by then a run asked for has either shown or failed. The last request is kept as one item in the store table, `PK=FleetHealth, SK=RunRequested` (`RequestedAt`, and `ExpiresAfter` so DynamoDB's TTL removes it later), written with a conditional `UpdateItem`: of several admins, tabs or Lambda instances clicking at once, exactly one starts the job. A refusal because the snapshot is fresh writes nothing.
- **When Lambda refuses the start.** The page answers 500, "The fleet job could not be started", without the AWS error, which is in this function's log (`AccessDeniedException`: the name is not the fleet function's, or Rudolph is in another account or region; `ResourceNotFoundException`: no such function). Nothing is recorded in the audit trail, since nothing ran, and the request still counts for the 15 minutes, so a broken setting cannot be used to call Lambda on every click.
- **Overlapping runs.** A run started from the page can overlap the scheduled one, since Rudolph's fleet function has no reserved concurrency. That is safe, by Rudolph's design rather than by anything here (its `internal/snapshot`, and "Overlapping runs" in its `docs/fleet-health.md`): each run writes its rows under its own snapshot ID, made from the time the run started and a random suffix, and only then moves the pointer, on the condition that the pointer does not already name a newer snapshot. So the pages never show half a snapshot or a mix of two runs, the run that started later wins whichever finishes first, and a run that fails leaves the pointer where it was. Each run costs what a daily run costs, about 3.5 read units and 2.5 write units a Mac (Rudolph's figures), and its rows expire after 3 days like any other run's; the 15-minute guard caps that at 96 runs a day. Lambda's own metrics count a run started here like any other, so Rudolph's fleet job alarm (no successful run for N days) also counts a successful one from the page.

### Running the ranker from the web view

Rudolph's ranker rebuilds the top lists on its schedule, every hour by default, so a change that alters them (a global rule added for an unknown binary, which the unknown lists then name) shows on **Top blocked**, **Top allowed** and **Top unknown** only after the next run, and later still with a schedule limited to working hours. Set `ranker_function_name` to the name of Rudolph's ranker Lambda, `<rudolph prefix>_rudolph_ranker` (for example `production_rudolph_ranker`; Rudolph's Terraform names it `${var.prefix}_rudolph_ranker`), and admins get a **Run the ranker now** button on **Admin** (`/admin`). The top-list pages link admins to it. It works as the fleet job's button does, so this section says only what differs.

- **The variable and the environment variable.** `ranker_function_name` is checked as `fleet_function_name` is, defaults to `""`, and needs Rudolph in the same account and region. The module sets `RUDOLPH_WEB_RANKER_FUNCTION` from it, empty when `enable_editing` is `false`, and the app refuses to start with it set and `RUDOLPH_WEB_EDITING` not `true`. The two functions are independent: either variable can be set without the other.
- **What a click does.** `POST /admin/ranker/run` (admins only, same-origin only, and the route exists only with editing on and a ranker function name) asks Lambda for one asynchronous run and returns at once; a run takes from seconds to a couple of minutes, up to the function's 5-minute timeout. The admin page then says "Started: the top lists update in a few minutes."; reload a top list to see the new "Generated" time. The start is recorded in the audit trail as `ranker.run` on `ranker`. A run that fails leaves the lists as they were, with its error in the ranker's log, and Rudolph's function retries no failed asynchronous run (`maximum_retry_attempts = 0`).
- **How often.** A click is refused with 409 Conflict, saying how many minutes to wait, while the last ranker request or the current top lists are less than 15 minutes old. The lists' time is `GeneratedAt` on the events table's pointer `Top#Blocked#1` / `Current`, read with one `GetItem` that `ReadRudolphEvents` already allows: one run stamps all twenty pointers with the same time and moves that one first. The last request is one more item in the store table, `PK=FleetHealth, SK=RankerRunRequested`, written like the fleet job's marker. It is there, not beside the lists, because the role only reads the events table. The two guards are separate: a fleet run or a fresh fleet snapshot never refuses the ranker, and the reverse.
- **Without an events table.** With `events_dynamodb_table_name` empty the web view shows no top lists and cannot read their time, so the freshness check is skipped and only the marker limits the button to one start every 15 minutes. The button still works, because the ranker is Rudolph's and writes to Rudolph's events table whether or not this view reads it.
- **When Lambda refuses the start.** As for the fleet job: 500, "The ranker could not be started", the AWS error in this function's log, nothing recorded in the audit trail, and the request still counts for the 15 minutes.
- **Overlapping runs.** A run started from the page can overlap a scheduled one, since Rudolph's ranker has no reserved concurrency. That is safe, by Rudolph's design rather than by anything here ("Top binaries" in its `docs/events-table.md`, its `internal/ranker` and `internal/snapshot`; `cmd/ranker` only reads the table names and calls it, holding nothing between runs). Each run folds the day counters in memory and writes every list under its own snapshot ID, made from the time the run started and a random suffix, so two runs never write the same rows. Only when all its rows are written does a run move each of the twenty pointers, one conditional `PutItem` each, on the condition that the pointer is absent or names an older snapshot. So a page never shows half a snapshot, a run that started earlier never moves a pointer back whichever finishes first, and a run that fails or times out leaves the pointers where they were. While two overlapping runs are both moving pointers, some lists can briefly be from one run and some from the other; each list is whole, and they all end on the later run. The ranker writes nothing but its snapshot rows and pointers, so a second run cannot double a count: the day counters it reads are eventupload's. Each run costs what a scheduled run costs (Rudolph's estimate is under one US cent for 1,000 Macs and about three for 100,000) and its rows expire after 8 days like any other run's; the 15-minute guard caps that at 96 runs a day. A failed run counts in Rudolph's `lambda_errors` alarm like a scheduled one.

### Upgrading: run the ranker now

This release adds the **Run the ranker now** button (see [Running the ranker from the web view](#running-the-ranker-from-the-web-view)) and moves **Run the fleet job now** from **Fleet** to **Admin** beside it; **Fleet** and the top-list pages link admins there. It also shortens the machine page's update-needed note and keeps the CEL help page's try answer in view. Those are code only. The ranker button needs one new Terraform variable and, once that is set, one new IAM statement.

1. **Rudolph needs nothing new**: its ranker has refused to move a pointer back since the release that added it (Rudolph's upgrade step 8), and its function is invoked by a role of the same account, which that role's own policy allows. No change to Rudolph's Terraform or to its function's permissions.
2. **Add the new variable.** `make plan`, `make deploy` and `make justdeploy` refuse an existing environment until it has `ranker_function_name`, as `envcheck` requires (see [Upgrading an existing environment](#upgrading-an-existing-environment)): add the `ranker_function_name` variable to its `_variables.tf`, the `ranker_function_name = var.ranker_function_name` argument to its `main.tf`, and `"ranker_function_name"` to its `config.auto.tfvars.json`, as in the example.
3. **Set it to Rudolph's ranker function**: `"ranker_function_name": "<rudolph prefix>_rudolph_ranker"`, with the `prefix` of Rudolph's own deployment, which is not necessarily this one's. The name is on Rudolph's function in the Lambda console; Rudolph's Terraform names it `${var.prefix}_rudolph_ranker`. Leave it `""` to deploy without the button, and `enable_editing` must be on for it to do anything. `fleet_function_name` stays as it is.
4. **Run `make plan` and read it before `make deploy`.** With the name set and editing on it should show exactly two resources changing in place and nothing created or destroyed:
   - `module.rudolph_web.aws_iam_role_policy.web`: the policy gains one statement, `RunRudolphRanker`, allowing `lambda:InvokeFunction` on `arn:aws:lambda:<region>:<account>:function:<rudolph prefix>_rudolph_ranker`. Check the ARN names Rudolph's ranker function and ends there, with no `:*` and no wildcard, and that no other statement changes: `RunRudolphFleetJob`, if you have it, is untouched, and `WriteRudolphRules` already covers the new marker.
   - `module.rudolph_web.aws_lambda_function.web`: the new code, and `RUDOLPH_WEB_RANKER_FUNCTION` added to the environment with that name.

   With the variable left empty, or with `enable_editing` off, the plan shows only the function changing (the new code and an empty `RUDOLPH_WEB_RANKER_FUNCTION`) and nothing in the role.
5. **Smoke test**, signed in with `Rudolph.Admin`:
   - Open **Top blocked**. Below the list a line ends "Run it now on the admin page". Note the "Generated" time and follow the link.
   - On **Admin** there is a **Run the ranker now** button, and **Run the fleet job now** beside it if `fleet_function_name` is set. Click **Run the ranker now**. If the lists are at least 15 minutes old, the page comes back with "Started: the top lists update in a few minutes." Reload **Top blocked** after a minute or so: "Generated" shows the new time. If the lists are younger, you get 409 "Not started" with the minutes to wait, which is the guard working; try again then.
   - Click it again at once: 409 Conflict, "Not started", "It can be run again in 15 minutes" or fewer.
   - If `fleet_function_name` is set, click **Run the fleet job now** straight after: it is not refused because of the ranker (only if the fleet snapshot itself is younger than 15 minutes).
   - Open **Audit**: one `ranker.run` entry on `ranker` with your name, and none for the refused click.
   - Open **Fleet**: the button is gone from there, and a line links to the admin page instead.
   - Sign in as someone with only `Rudolph.Viewer`: the top lists and **Fleet** show no such link.
   - If the click answers 500 "The ranker could not be started", read this function's log for the AWS error, fix `ranker_function_name`, deploy, and try again after 15 minutes.

**Rolling back** the button is setting `ranker_function_name` to `""` and deploying: the statement, the environment variable's value, the button, the links and the route go away together. The marker item, if one was written, expires by itself. Rolling back the code as well puts **Run the fleet job now** back on **Fleet**; the previous release ignores `RUDOLPH_WEB_RANKER_FUNCTION` and the `RunRudolphRanker` statement, so the Terraform can stay or go.

### Upgrading: run the fleet job now

Since the release above the button is on **Admin**, not **Fleet**; where the steps below say **Fleet** for the button and its notice, read **Admin**. This release adds the **Run the fleet job now** button (see [Running the fleet job from the web view](#running-the-fleet-job-from-the-web-view)), tabs for the Rules and Events sections, and right-aligned headings for numeric columns. The tabs and headings are code only. The button needs one new Terraform variable and, once that is set, one new IAM statement.

1. **Rudolph needs its upgrade step 28**, which created the fleet job; nothing newer, and no change to Rudolph's Terraform or to its function's permissions: the function is invoked by a role of the same account, which that role's own policy allows.
2. **Add the new variable.** `make plan`, `make deploy` and `make justdeploy` refuse an existing environment until it has `fleet_function_name`, as `envcheck` requires (see [Upgrading an existing environment](#upgrading-an-existing-environment)): add the `fleet_function_name` variable to its `_variables.tf`, the `fleet_function_name = var.fleet_function_name` argument to its `main.tf`, and `"fleet_function_name"` to its `config.auto.tfvars.json`, as in the example.
3. **Set it to Rudolph's fleet function**: `"fleet_function_name": "<rudolph prefix>_rudolph_fleet"`, with the `prefix` of Rudolph's own deployment, which is not necessarily this one's. The name is on Rudolph's function in the Lambda console; Rudolph's Terraform names it `${var.prefix}_rudolph_fleet`. Leave it `""` to deploy without the button, and `enable_editing` must be on for it to do anything.
4. **Run `make plan` and read it before `make deploy`.** With the name set and editing on it should show exactly two resources changing in place and nothing created or destroyed:
   - `module.rudolph_web.aws_iam_role_policy.web`: the policy gains one statement, `RunRudolphFleetJob`, allowing `lambda:InvokeFunction` on `arn:aws:lambda:<region>:<account>:function:<rudolph prefix>_rudolph_fleet`. Check the ARN names Rudolph's fleet function and ends there, with no `:*` and no wildcard, and that no other statement changes.
   - `module.rudolph_web.aws_lambda_function.web`: the new code, and `RUDOLPH_WEB_FLEET_FUNCTION` added to the environment with that name.

   With the variable left empty, or with `enable_editing` off, the plan shows only the function changing (the new code and an empty `RUDOLPH_WEB_FLEET_FUNCTION`) and nothing in the role.
5. **Smoke test**, signed in with `Rudolph.Admin`:
   - Open **Fleet**. Below the lists there is a **Run the fleet job now** button. Note the "Generated" time.
   - Click it. If the snapshot is at least 15 minutes old, the page comes back with "Started: the fleet lists update in a few minutes." Reload after a minute or so: "Generated" shows the new time. If the snapshot is younger, you get 409 "Not started" with the minutes to wait, which is the guard working; try again then.
   - Click it again at once: 409 Conflict, "Not started", "It can be run again in 15 minutes" or fewer.
   - Open **Audit**: one `fleet.run` entry on `fleet` with your name, and none for the refused click.
   - Sign in as someone with only `Rudolph.Viewer`, or look at **Fleet** in an environment with editing off: there is no button.
   - If the click answers 500 "The fleet job could not be started", read this function's log for the AWS error (see above), fix `fleet_function_name`, deploy, and try again after 15 minutes.

**Rolling back** is setting `fleet_function_name` to `""` and deploying: the statement, the environment variable's value, the button and the route go away together. The marker item, if one was written, expires by itself.

### Upgrading: rule editing, and CLI commands only with editing off

This release lets admins change existing rules (see [Editing](#editing)), adds **Add a rule** links to the execution events, and shows the pages' copy-and-paste CLI commands only when editing is off. There is no Terraform change, no IAM change and no Rudolph change; deploy with `make deploy`.

- An environment with editing on loses the folded **Commands** and the **Rudolph CLI** column on every page, for viewers as well as admins. One with `enable_editing` set to `false` looks as before.
- The writes are ones `WriteRudolphRules` already grants on the partitions it already lists: `PutItem` and `UpdateItem` on `MachineRules#*`, transactions of `Put` and `Update` items on `GlobalRules` and `RulesFeed`, and, for a group rule, the transactions adding a group rule and collecting its allowed executions already make (`GroupRules#*`, `GroupRegistry`, `EventCollection`). The reads are `GetItem` on the store table, which `ReadRudolphStore` allows for every key, and the `rule.update` entries go through `AppendRudolphAudit` as before.
- A rules page costs nothing more to load. Saving an edit costs a `GetItem` of the rule for the page's check and another before the write; a group rule's write also reads the registry, the group's rule keys and the collection index, as adding one does.

### Upgrading: configuration editing adds `GlobalConfig`

This release lets admins change a Mac's configuration and the global configuration, and request clean syncs (see [Editing](#editing)). A Mac's configuration is under `Machine#*`, already granted, but the global configuration row is `PK=GlobalConfig`, which the `WriteRudolphRules` statement now lists among its leading keys, exactly rather than as a prefix. Run `make plan` and then `make justdeploy` with the new module: the plan shows `"GlobalConfig"` being added to that statement's `dynamodb:LeadingKeys` condition and nothing else in the role. Until you apply, everything else works, including a Mac's configuration and clean syncs, but saving the global configuration form fails with a 500 and the function logs an `AccessDenied` from DynamoDB; nothing is written or recorded. An environment with `enable_editing` set to `false` has no write statement and nothing changes.

### Upgrading: group management adds `BatchWriteItem`

This release lets admins create, change and delete device groups and assign them to Macs (see [Editing](#editing)). Deleting a group together with its rules needs `dynamodb:BatchWriteItem`, which the `WriteRudolphRules` statement now grants, still limited to the same partitions. Run `make plan` and then `make justdeploy` with the new module: the plan shows `dynamodb:BatchWriteItem` being added to that statement and nothing else in the role. Until you apply, everything else works, but deleting a group that has rules with **also delete its rules** ticked fails with a 500 and the function logs an `AccessDenied` from DynamoDB. Nothing is deleted, though for a group with more than 25 rules Rudolph cannot tell that, so the audit trail gets a "failed part-way" entry, as the CLI's would. An environment with `enable_editing` set to `false` has no write statement and nothing changes.

### Upgrading: CEL rules

This release lets admins add rules with the CEL policy and adds the **CEL rules** page (`/rules/cel`; see [Editing](#editing)). There is no Terraform change and no Rudolph change: the expression is stored in the rule row's `CELExpr` attribute in the partitions `WriteRudolphRules` already grants, and Rudolph already sends it to Santa. The page reads nothing from DynamoDB.

### Upgrading: group file access override and group rule collection

This release shows each device group's file access override (on `/groups` and each group's page, the ungrouped group's included) and lets admins set or remove it in the group's folded **Change settings** form beside the client mode; a Mac's Configuration table marks an `OverrideFileAccessAction` that comes from one of its groups with `(group <name>)`. It also lets admins turn collection of allowed executions on and off for group rules, marks collecting group rules for everyone, and offers the matching CLI commands on the group's page.

1. **Deploy Rudolph through its upgrade step 30 first** (fork commit `019bf42`): step 29 ("File access override per group" in Rudolph's `docs/deploy.md`) makes Rudolph send a group's override, and step 30 makes eventupload store what a flagged group rule allows. Follow step 30's order there, IAM before code. Against an older Rudolph the web view still saves both, but Macs keep getting their own or the global override, and nothing is stored for a flagged group rule.
2. **Then deploy rudolph-web** with `make deploy`. `make plan` shows the function's code changing and nothing in the role.

**No IAM or Terraform change is needed in rudolph-web.** This was checked against what Rudolph's functions call at `019bf42`, not assumed:

- A group's settings are one `UpdateItem` on `GroupRegistry`/`Current` (`groups.ChangeSettings`, which `groups.SetClientMode` and `groups.SetFileAccessOverride` wrap), after a `GetItem` of the registry. `WriteRudolphRules` already lists `GroupRegistry`.
- Collecting a group rule (`groups.SetCollectAllowedEvents`) reads the registry and the rule with `GetItem`, then makes one `TransactWriteItems` call holding two `Update` items: the rule row in `GroupRules#<group>` and the index item `EventCollection`/`Rules`. A transaction has no IAM action of its own; DynamoDB checks `dynamodb:UpdateItem` for each `Update` item, which `WriteRudolphRules` already grants on `GroupRules#*` and `EventCollection`.
- Adding, replacing or removing a group rule, and deleting a group, now also take the rule out of the index: a `GetItem` of `EventCollection`/`Rules`, then an `Update` item on it in the rule's transaction, or an `UpdateItem` on it when a group is deleted. Both are covered by the same grants.
- None of these calls holds a `ConditionCheck` item, so `dynamodb:ConditionCheckItem` is not needed. Rudolph's step 30 adds that action, and reads of `GroupRegistry`, `GroupRules#*` and `Machine#*`, to **Rudolph's own** eventupload role, which is a different role from rudolph-web's.
- The reads are `GetItem` on the store table, which `ReadRudolphStore` allows for every key, and the audit entries (`config.update` and `rule.update` on `group:<name>` or `ungrouped`) go through `AppendRudolphAudit` as before.

A group page costs admins with editing on one more `GetItem`, of the global configuration, to say whether `EnableAllEventUpload` is on; a viewer's group page does not make it. A Mac's page makes no new read: the override comes from the group registry it already reads.

### Upgrading: client mode per device group

This release shows each device group's client mode (on `/groups` and each group's page, the ungrouped group included) and lets admins set or remove it with the group's folded **Change settings** form, as `rudolph config update --group <name>` and `--ungrouped` do; a Mac's Configuration table marks a client mode that comes from one of its groups with `(group <name>)`. Rudolph sends a group's mode only from fork commit `8e6162f`: deploy that Rudolph (or a later one) first, or the modes the web view saves are stored and shown but every Mac keeps getting its own or the global mode. There is no Terraform change: a group's mode lives in the `GroupRegistry` item, which `WriteRudolphRules` already lists, and the audit entry (`config.update` on `group:<name>` or `ungrouped`) goes through `AppendRudolphAudit` as before. Setting the ungrouped group's mode registers `rudolph:ungrouped` first, as the CLI does. A Mac's page now reads the group registry for every viewer (one more `dynamodb:GetItem`, through `ReadRudolphStore`).

### Upgrading: group members

This release adds a members page to each registered group (`/groups/<name>/members`), read from the member rows (`GroupMembers#<group>`/`<machine id>`) Rudolph keeps from fork commit `6a20ffe`, and assigning or removing a Mac's group on the web now writes the group's member row in the same transaction as the Mac's `Groups` row, through Rudolph's own `groups` package.

1. **Upgrade Rudolph first**, following its upgrade step 19 ("Group members" in Rudolph's `docs/deploy.md`): apply its IAM change (`GroupMembers#*` in the Lambdas' write statement) on its own, then deploy its Lambdas, then run `rudolph group members --rebuild` once to write the rows of Macs whose groups have not changed since. Until the rebuild, the members page lists only the Macs whose groups changed after the upgrade.
2. **Then apply rudolph-web.** Run `make plan` and then `make justdeploy` with the new module: the plan shows `"GroupMembers#*"` being added to the `WriteRudolphRules` statement's `dynamodb:LeadingKeys` condition and `dynamodb:BatchGetItem` being added to `ReadRudolphStore`, and nothing else in the role. Until you apply, assigning or removing a group on a Mac's page fails with a 500 and the function logs an `AccessDenied` from DynamoDB (the transaction is refused whole, so nothing is written or recorded), and the members page fails with a 500 for any group with members. An environment with `enable_editing` set to `false` has no write statement and gets only the `ReadRudolphStore` change.

A Mac's groups changed by an older rudolph-web, between Rudolph's upgrade and this one, have no matching member row: run `rudolph group members --rebuild` again after deploying this release if admins changed groups on the web in that window.

### Upgrading: top unknown binaries

This release adds **Top unknown** (`/events/top-unknown`), which reads the `Unknown`, `UnknownBlocked` and `UnknownAllowed` lists that Rudolph's ranker writes from the release that counts unknown decisions. The role needs nothing new: it already reads the events table with `dynamodb:GetItem` and `dynamodb:Query`. Deploy that Rudolph first. Until its ranker has run, the page says the list has not been computed yet; with an older Rudolph it always says so. The lists start on the day the upgraded Rudolph is deployed, because older day counters have no unknown counts, so a 7-day list is complete a week later and a 90-day list after 90 days. Rows marked with a global rule need the ranker to know the store table (`DYNAMODB_NAME` in Rudolph); without it no row is marked.

### Upgrading: file access events

This release adds **File access events** (`/events/file-access`, linked from the events page and each Mac's page), which reads the `FileAccess#<machine>` items Rudolph stores in its events table from 85eee68. Deploy that Rudolph (85eee68 or later) first; with an older one the list is always empty. The role needs nothing new: it already reads the events table and its indexes with `dynamodb:Query`. Santa uploads file access events whenever a sync server is configured, but the file access policy that produces them comes from the Macs' configuration profile (`FileAccessPolicy`), not from Rudolph, so the list stays empty until a profile sets one. Events start when the upgraded Rudolph is deployed; earlier uploads were not stored.

### Upgrading: IAM review

This release tightens the role after an IAM review; nothing in the app changes. Run `make plan` and then `make justdeploy` (`terraform apply`) with the new module: the plan changes only the role's policy, adding a `Null` check on `dynamodb:LeadingKeys` to `WriteRudolphRules` and `AppendRudolphAudit`, and to `AppendRudolphAudit` a condition refusing a `PutItem` that sets `ExpiresAfter` (see [the note on audit entries](#what-it-changes)). There is no Rudolph change. An environment with `enable_editing` set to `false` has neither statement and nothing changes.

### Upgrading: page links

This release changes the form of the pagination cursors (see "Authenticated cursors" in the README). There is no Terraform change and no Rudolph change. A page link made before the deploy, in an open tab or a bookmark, that carries a `cursor` answers 400 "This page link is invalid or has expired. Start again from the first page." afterwards, as after rolling the cookie key; first pages, filters and every other link are unaffected.

### Upgrading: editing is now on by default

`enable_editing` used to default to `false`; the module and the example environment now default it to `true`. An environment whose `config.auto.tfvars.json` sets `"enable_editing": false`, as the example used to, stays read-only. One that leaves `enable_editing` unset gets editing on at the next apply if its `_variables.tf` defaults it to `true` (for example after copying the new example's `_variables.tf`) or its `module "rudolph_web"` block does not pass it. Either way, check `make plan` before applying: turning editing on shows as `RUDOLPH_WEB_EDITING` changing to `true` on the function and the two statements above being added to the role, giving it `dynamodb:PutItem`, `dynamodb:UpdateItem` and `dynamodb:DeleteItem` on the store table only, limited by `dynamodb:LeadingKeys` to Rudolph's rule, rules feed, machine, group, event collection and audit partitions (the audit trail with `PutItem` only). Anyone holding `Rudolph.Admin` can then use the forms. To keep the environment read-only, set `"enable_editing": false` in its `config.auto.tfvars.json` before you apply.

### The audit trail

Every change is recorded in Rudolph's audit trail (Rudolph's `pkg/model/audit`, in the store table under `Audit#<UTC day>`), exactly as the CLI records its own: the same actions (`rule.add`, `rule.remove`, `rule.update` for editing a rule in place and for collecting allowed executions, `config.update`, `config.temporary-mode`, `config.end-temporary-mode`, `group.create`, `group.update`, `group.delete`, `group.add`, `group.remove`), targets (`global`, `machine:<machine ID>`, `group:<name>`, `ungrouped`) and summaries, with the actor `web:<username> (<Entra object ID>)` instead of the CLI's `cli:<user>@<host>`. Entries are never expired. A write that fails records nothing; a write that succeeded but could not be audited is kept, as with the CLI, and the page says so (500) and the function logs it.

Rudolph's daily fleet job records one more kind of entry, which neither the CLI nor the web view writes: `rule.expire`, actor `system:fleet-job`, target `machine:<machine ID>`, for each machine rule that has expired, with a summary like `rule.add`'s ending in `expired <time>`. The entry is dated at the expiry, not at the job's run, so it is listed where the rule ran out, in line with the Mac's other entries, and appears up to a day after the expiry. It needs a Rudolph release with the fleet job's rule expiries deployed (Rudolph's upgrade step 39); the web view needs no change to its role or to the Rudolph module pin, since it only reads the entries.

`/admin/audit` (admins only, linked from `/admin` and from the navigation) lists the entries of the last 30 days or, with `?days=90`, the last 90 days, newest first, from the CLI, the web view and the fleet job alike, each with its actor as stored and a machine target linking to the Mac's page, one page at a time like the other lists (50 entries a page, with a next-page link). The next-page link carries Rudolph's audit cursor inside the web view's signed cursor, so it cannot be edited or reused for another list. The signature also covers the window, and the link keeps `days=90`, so a link from the 30-day pages cannot be turned into one that pages the 90-day window. Those two windows are all the audit page offers, since Rudolph reads one partition for each day: any other `days` value is answered 400, and for older entries, up to 400 days back, the page sends admins to `rudolph audit --since 400d` on `/admin/cli#maintenance`.

The page is read-only and exists whether or not editing is on, so with `enable_editing` set to `false` admins can still see who changed what with the CLI (`cli:<user>@<host>`). It reads the trail through `ReadRudolphStore` (`dynamodb:Query`), not through either write statement. Viewers get the same 403 for it as for everything under `/admin`.

`/admin/config` (admins only, linked as "Settings" in the navigation) likewise exists whether or not editing is on: it shows the global configuration with one `dynamodb:GetItem` through `ReadRudolphStore`, and the minimum Santa version with one more. With editing on it is also the form that changes it (see [Editing](#editing)); without, use `rudolph config update --global`.

### Useful CLI commands, rule search and the rules download

Three more things are read-only and exist whether or not editing is on. None needs IAM beyond `ReadRudolphStore`.

`/admin/cli` (admins only, linked as "CLI" in the navigation and from `/admin`) is a reference of the Rudolph CLI commands that the web view has no page for: setting up the CLI and the three roles of Rudolph's `docs/cli-iam.md`, a rule made from a file on the admin's own Mac, bulk rules, retiring a Mac, the two commands Rudolph's upgrade notes ask for, and maintenance. Each command is built with `cli_env` like the pages' other commands and is a line of the contract Rudolph runs against its CLI. The page makes no read of the table. A Mac's page shows admins a **Retire this Mac** link to `/admin/cli?machine=<machine ID>#retire`, which fills that Mac into the `machine forget` commands; the `machine` value is checked as one machine UUID and anything else is answered 400, since it would be pasted into a shell.

The identifier search is open to viewers as well as admins: `/rules?identifier=<identifier>` (optionally with `type=`) and `/machines/<machine ID>?identifier=<identifier>` search the global rules, or that Mac's machine rules, for a whole identifier, and show every field of what they find. Each search is at most five `dynamodb:GetItem` calls (one for each rule type the identifier has the shape of; one when a type is given), so it costs the same however many rules there are. A value that is not a rule identifier is answered 400 before anything is read.

`/admin/rules/export.csv` and `/admin/rules/export.json` (admins only; **Download CSV** and **Download JSON** on `/rules`) download every global rule as a file. The file is written by Rudolph's `pkg/rulesfile`, the package behind `rudolph rules export`, so it is the same file byte for byte and `rudolph rules import` reads it. A download is limited to 10,000 global rules, because it is built inside one invocation of the function: 10,000 ordinary rules are eleven Queries and about 1.6 MB of CSV or 2.3 MB of JSON, against the function's 10 second timeout and Lambda's 6 MB response. With more rules, with rules too large to fit that response, or when reading them takes longer than 6 seconds, the page sends nothing (never part of the rules) and points to `rudolph rules export` on `/admin/cli#bulk-rules`. A download is a read: it records no audit entry, as the CLI's export records none, so the audit trail does not show who downloaded the rules; the function's log does, with one `global rules downloaded` line for each download giving the admin's Entra object ID (as the `sign-in` line does), the format and the number of rules. The response is an attachment with `Cache-Control: no-store` and `X-Content-Type-Options: nosniff`, and viewers get the same 403 as for everything under `/admin`.

### Upgrading: CLI commands page, rule search, 90-day audit window and rules download

There is no Terraform change and no IAM change; deploy with `make deploy`. Two things to know:

- **Rudolph pin.** The download imports Rudolph's `pkg/rulesfile`, so `go.mod` must pin a Rudolph commit that has it (see [The Rudolph module pin](#the-rudolph-module-pin)). Only the web view's build needs it: the deployed Rudolph does not have to be upgraded.
- **Audit page links.** A next-page link of the audit trail made before this release no longer verifies, because links are now bound to the 30-day or 90-day window. Anyone with such a page open, or bookmarked, gets a 400 asking them to start again from the first page; reloading `/admin/audit` is all it takes.

### The Rudolph module pin

The writer imports Rudolph's packages under their module path, `github.com/airbnb/rudolph`, from the owner's fork, which has the audit trail and the web contract. `go get` cannot resolve a fork under another module path, so `go.mod` pins it with a `replace` to a pseudo-version of a pushed commit:

```
require github.com/airbnb/rudolph v0.0.0-20261122142752-019bf425a1b4
replace github.com/airbnb/rudolph => github.com/turquoise-turtle/rudolph v0.0.0-20261122142752-019bf425a1b4
```

To move to a newer Rudolph commit, push it, then:

```sh
COMMIT=<full or 12-character commit hash>
V=$(go list -m -f '{{.Version}}' github.com/turquoise-turtle/rudolph@$COMMIT)
go mod edit -require=github.com/airbnb/rudolph@$V -replace=github.com/airbnb/rudolph=github.com/turquoise-turtle/rudolph@$V
go mod tidy
go test ./...    # and the integration tests, against DynamoDB Local
```

Check `git diff go.mod` afterwards: Rudolph's own requirements must not force an upgrade you did not intend. When Rudolph changes a writer the web view uses, or adds a partition one of them writes, update the `WriteRudolphRules` leading keys to match.

To develop against a local Rudolph checkout without pushing, do not commit a `replace` to a local path. Use a workspace instead, which `go.mod` never sees:

```sh
go work init . ../rudolph      # go.work is ignored by .gitignore
go test ./...
rm go.work go.work.sum         # back to the pinned commit
```

---

## Rolling the secrets

Both values are read once per cold start and cached, so a rotation takes effect as execution
environments recycle. To make that immediate, force new ones:

```sh
aws lambda update-function-configuration --region "$REGION" \
  --function-name "${PREFIX}_rudolph_web" \
  --description "rolled $(date -u +%FT%TZ)"
```

Every existing execution environment is replaced, so the next request is a cold start that re-reads
Parameter Store. `make deploy` has the same effect.

### The cookie key

```sh
aws ssm put-parameter --region "$REGION" \
  --name "/$PREFIX/rudolph-web/cookie-key" \
  --type SecureString --overwrite \
  --value "$(openssl rand -base64 32)"
```

Then force new execution environments as above.

Rolling the cookie key invalidates every session: users sign in again. It also changes the derived
cursor key, so a page link someone is holding returns 400 until they reload the first page. During
the roll, requests served by an old execution environment still accept old cookies; the two keys
coexist only that briefly, and there is no dual-key window by design.

### The Entra client secret

Order matters, so that no request is served with a secret Entra has already rejected:

1. In the app registration, **create a second client secret**. Both are valid at once.
2. Write it over the parameter:

   ```sh
   aws ssm put-parameter --region "$REGION" \
     --name "/$PREFIX/rudolph-web/client-secret" \
     --type SecureString --overwrite --value "$(cat)"
   ```

3. Force new execution environments, and sign in once to confirm.
4. **Delete the old secret** in Entra.

The secret is only used to redeem the authorization code at `/auth/callback`, so a stale one breaks
new sign-ins, not existing sessions.

---

## Day to day

```sh
make plan                  # terraform plan for $ENV
make deploy                # test, build, init, apply
make destroy               # tear the environment down
make tf-check              # fmt -check, init -backend=false, validate, then the module's terraform tests (mock providers); touches no AWS account, needs the network the first time
make test                  # go vet + go test, including the Terraform static checks
make deps-check            # govulncheck (fails on a vulnerability), then outdated or deprecated modules
```

`make deps-check` runs [govulncheck](https://go.dev/doc/security/vuln/) (pinned in the `Makefile`), which fails if a known vulnerability affects the web view's code, then lists every module in the build graph that has a newer version or is deprecated. That list is for information: it includes modules that only appear in other modules' `go.mod` files and are never built. Run it before a release and after updating dependencies (`go get -u ./...`, `go get -u -t ./...`, `go mod tidy`). The AWS SDK for Go v1 must not come back: `internal/depcheck` fails if it is required or built.

`make destroy` leaves the two SSM parameters behind unless Terraform created them; delete them with
`aws ssm delete-parameter` if you mean to.

Logs:

```sh
aws logs tail "/aws/lambda/${PREFIX}_rudolph_web" --follow
```

The function logs JSON to stderr and never logs secrets, cookies or tokens.

## Troubleshooting

| Symptom | Cause |
|---|---|
| `make plan` or `make deploy` stops with "does not match the example environment" | The environment was created from an older release; see [Upgrading an existing environment](#upgrading-an-existing-environment). |
| Every request 500s, logs say `config: RUDOLPH_WEB_REDIRECT_URL is required` | `base_url` is still empty; see [First deploy](#first-deploy). |
| Logs say `config: ... parameter ... is empty` or `must decode to 32 bytes` | The parameter still holds the placeholder, or the cookie key is not base64 of 32 bytes. |
| Logs say `AccessDeniedException` on `ssm:GetParameter` | The parameter name does not match `client_secret_ssm_parameter` / `cookie_key_ssm_parameter`, or it is encrypted with a key the role cannot use — set `ssm_kms_key_arn`. |
| Entra shows `AADSTS50011: redirect URI mismatch` | The registered redirect URI is not exactly the `redirect_url` output. |
| Logout leaves you on Entra's signed-out page | `post_logout_redirect_url` is not registered on the app registration. |
| Sign-in works, every page is 403 | The account has no `Rudolph.Viewer` or `Rudolph.Admin` assignment. |
| `POST /auth/logout` returns 403 | The browser's `Origin` does not match `base_url`; you are reaching the app through a hostname it was not configured with. |
| Data pages return 503 | Every data page: `RUDOLPH_WEB_DYNAMODB_TABLE` is not set on the function (a deployment not made from the module). Only the events and top list pages: `RUDOLPH_WEB_EVENTS_TABLE` is not set (`events_dynamodb_table_name` empty). |

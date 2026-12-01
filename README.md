# Gogios

![Gogios](gogios-small.png "Gogios")

Gogios is a lightweight and minimalistic monitoring tool not designed for large-scale monitoring. It is ideal for monitoring self-hosted servers on a tiny scale, such as only a handful of servers or virtual machines (e.g. my personal infrastructure). If you have limited resources to monitor and require a simple yet effective solution, Gogios is an excellent choice. However, for larger environments with more complex monitoring requirements, it might be necessary to consider other monitoring solutions better suited for managing and scaling with increased monitoring demands.

You can also read about it in this blog post: https://foo.zone/gemfeed/2023-06-01-kiss-server-monitoring-with-gogios.html

## Example alert

This is an example alert report received via E-Mail. Whereas, `[C:2 W:0 U:0 S:0 OK:51]` means that we've got two alerts in status critical, 0 warnings, 0 unknowns, 0 stale alerts (last check too far in the past) and 51 OKs.

```
Subject: GOGIOS Report [C:2 W:0 U:0 S:0 OK:51]

This is the recent Gogios report!

# Alerts with status changed:

OK->CRITICAL: Check ICMP4 vulcan.buetow.org: Check command timed out
OK->CRITICAL: Check ICMP6 vulcan.buetow.org: Check command timed out

# Unhandled alerts:

CRITICAL: Check ICMP4 vulcan.buetow.org: Check command timed out
CRITICAL: Check ICMP6 vulcan.buetow.org: Check command timed out

# Stale alerts:

There are no stale alerts...

Have a nice day!
```

## Installation

The canonical Go module and clone URL is `github.com/snonux/gogios`. Install from source with `go install github.com/snonux/gogios/cmd/gogios@latest` (or the compile steps below). Prebuilt release archives are no longer published from this repository. Use `go get github.com/snonux/gogios@latest` for tags at `v1.4.6` and newer; older tags still declare the former `codeberg.org/snonux/gogios` module path.

### Compiling and installing Gogios

This README is primarily written for OpenBSD, but applying the corresponding steps to any Unix-like (e.g. Linux-based) operating system should be easy. On systems other than OpenBSD, you may always have to replace `does` with the `sudo` command and replace the `/usr/local/bin` path with `/usr/bin`.

To compile and install Gogios on OpenBSD, follow these steps:

```
git clone https://github.com/snonux/gogios.git
cd gogios
go build -o gogios cmd/gogios/main.go # Or, alternatively: `mage build`.
doas cp gogios /usr/local/bin/gogios
doas chmod 755 /usr/local/bin/gogios
```

You can use cross-compilation if you want to compile Gogios for OpenBSD on a Linux system without installing the Go compiler on OpenBSD. Follow these steps:

```
export GOOS=openbsd
export GOARCH=amd64
go build -o gogios cmd/gogios/main.go
```

On your OpenBSD system, copy the binary to `/usr/local/bin` and set the correct permissions as described in the previous section. All steps described here you could automate with your configuration management system of choice. I use Rexify, the friendly configuration management system, to automate the installation, but that is out of the scope of this document.

### Setting up user, group and directories

It is best to create a dedicated system user and group for Gogios to ensure proper isolation and security. Here are the steps to create the `_gogios` user and group under OpenBSD:

```
doas adduser -group _gogios -batch _gogios
doas usermod -d /var/run/gogios _gogios
doas mkdir -p /var/run/gogios
doas chown _gogios:_gogios /var/run/gogios
doas chmod 750 /var/run/gogios
echo if [ ! -d /var/run/gogios ]; then mkdir -p /var/run/gogios; fi | doas tee -a /etc/rc.local
echo chown _gogios:_gogios /var/run/gogios | doas tee -a /etc/rc.local
echo chmod 750 /var/run/gogios | doas tee -a /etc/rc.local
```

Please note that creating a user and group might differ depending on your operating system. For other operating systems, consult their documentation for creating system users and groups.

### Installing monitoring plugins

Gogios relies on external Nagios or Icinga monitoring plugin scripts. On OpenBSD, you can install the `monitoring-plugins` package with Gogios. The monitoring-plugins package is a collection of monitoring plugins, similar to Nagios plugins, that can be used to monitor various services and resources:

```
doas pkg_add monitoring-plugins
doas pkg_add nrpe # If you want to execute checks remotely via NRPE.
```

Once the installation is complete, you can find the monitoring plugins in the `/usr/local/libexec/nagios` directory, which then can be configured to be used in `gogios.json`.

## Configuration

### MTA

Gogios requires a local Mail Transfer Agent (MTA) such as Postfix or OpenBSD SMTPD running on the same server where the CRON job (see about the CRON job further below) is executed. The local MTA handles email delivery, allowing Gogios to send email notifications to monitor status changes. Before using Gogios, ensure that you have a properly configured MTA installed and running on your server to facilitate the sending of emails. Once the MTA is set up and functioning correctly, Gogios can leverage it to send email notifications.

You can use the mail command to send an email via the command line on OpenBSD. Here's an example of how to send a test email to ensure that your email server is working correctly:

```
echo 'This is a test email from OpenBSD.' | mail -s 'Test Email' your-email@example.com
```

Check the recipient's inbox to confirm the delivery of the test email. If the email is delivered successfully, it indicates that your email server is configured correctly and functioning. Please check your MTA logs in case of issues.

### Configuring Gogios

To configure Gogios, create a JSON configuration file (e.g., `/etc/gogios.json`). Here's an example configuration:

```
{
  "EmailTo": "paul@dev.buetow.org",
  "EmailFrom": "gogios@buetow.org",
  "CheckTimeoutS": 10,
  "CheckConcurrency": 2,
  "StaleThreshold": 3600,
  "StateDir": "/var/run/gogios",
  "Checks": {
    "Check ICMP4 www.foo.zone": {
      "Plugin": "/usr/local/libexec/nagios/check_ping",
      "Args": [ "-H", "www.foo.zone", "-4", "-w", "50,10%", "-c", "100,15%" ],
      "Retries": 3,
      "RetryInterval": 10,
      "RandomSpread": 60
    },
    "Check ICMP6 www.foo.zone": {
      "Plugin": "/usr/local/libexec/nagios/check_ping",
      "Args": [ "-H", "www.foo.zone", "-6", "-w", "50,10%", "-c", "100,15%" ],
      "Retries": 3,
      "RetryInterval": 10,
      "RunInterval": 300
    },
    "www.foo.zone HTTP IPv4": {
      "Plugin": "/usr/local/libexec/nagios/check_http",
      "Args": ["www.foo.zone", "-4"],
      "DependsOn": ["Check ICMP4 www.foo.zone"]
    },
    "www.foo.zone HTTP IPv6": {
      "Plugin": "/usr/local/libexec/nagios/check_http",
      "Args": ["www.foo.zone", "-6"],
      "DependsOn": ["Check ICMP6 www.foo.zone"]
    }
    "Check NRPE Disk Usage foo.zone": {
      "Plugin": "/usr/local/libexec/nagios/check_nrpe",
      "Args": ["-H", "foo.zone", "-c", "check_disk", "-p", "5666", "-4"]
    }
  }
}
```

* `EmailTo`: Specifies the recipient of the email notifications.
* `EmailFrom`: Indicates the sender's email address for email notifications.
* `CheckTimeoutS`: Sets the timeout for checks in seconds.
* `CheckConcurrency`: Determines the number of concurrent checks that can run simultaneously.
* `StaleThreshold`: Defines the threshold in seconds for considering a check stale if it hasn't been updated within this time frame.
* `StateDir`: Specifies the directory where Gogios stores its persistent state in a `state.json` file. 
* `Checks`: Defines a list of checks to be performed, each with a unique name, plugin path, and arguments. 

Adjust the configuration file according to your needs, specifying the checks you want Gogios to perform.

If you want to execute checks only when another check succeeded (status OK), use `DependsOn`. In the example above, the HTTP checks won't run when the hosts aren't pingable. They will show up as `UNKNOWN` in the report.

`Retries` and `RetryInterval` are optional check configuration parameters. In case of failure, Gogios will retry `Retries` times each `RetryInterval` seconds.

`RandomSpread` is an optional check configuration parameter. It will cause a random sleep of up to N seconds (specified by config by each check) before the check is being executed. This is useful to avoid all checks running at the same time.

`RunInterval` is an optional check configuration parameter. It defines the minimum interval in seconds between two executions of a check. This is useful if you run gogios more frequently than you want to run a specific check.

`Local` is an optional check configuration parameter. Set it to `true` for a check of the node Gogios runs on (disk, load, swap, ...). With peer failover (see below), a passive node still runs and notifies for its `Local` checks.

`Immediate` is an optional check configuration parameter. Set it to `true` for a check whose failure must not wait for `MinNotifyIntervalS` (see below): its transition into CRITICAL is mailed at once. All its other transitions, including its recovery, wait like those of any other check. It does not override a mute (see `OnlyIfNotExists`).

For remote checks, use the `check_nrpe` plugin. You also need to have the NRPE server set up correctly on the target host (out of scope for this document).

The `state.json` file mentioned above keeps track of the monitoring state and check results between Gogios runs, enabling Gogios only to send email notifications when there are changes in the check status.

### Notification batching (MinNotifyIntervalS)

Transitions into or out of CRITICAL are mailed right away; changes among OK, WARNING and UNKNOWN never trigger a mail by themselves. `MinNotifyIntervalS` (default 0, off) sets a minimum interval in seconds between two mails:

```json
{
  "MinNotifyIntervalS": 3600,
  "Checks": {
    "Check HTTPS www.example.org": {
      "Plugin": "/usr/local/libexec/nagios/check_http",
      "Args": ["-H", "www.example.org", "-S"],
      "Immediate": true
    }
  }
}
```

A transition is a difference between a check's status in a run and its status in the previous one. A check that is missing while its federated instance is unreachable makes no transition by that. A check that is new, including an alert that fires again after it was resolved, starts as UNKNOWN, or with its own previous status if that differs.

A federated instance can run a check several times between two runs of this one. Its report has the status of the check in its last two runs and the time of the last one. If it reports a change that it has not reported before, and the check had another status in between, that status counts too: a check that failed and recovered in between makes the transitions OK->CRITICAL and CRITICAL->OK, and one that recovered and failed again makes CRITICAL->OK and OK->CRITICAL. Only the time of the last one is known, so the mail says that the other one was earlier. Anything before the instance's last two runs remains unnoticed. A report that repeats the last change is not mailed again, whether the instance has stopped or the endpoint was unreachable in between. There are three limits:

* A previous status of UNKNOWN can also mean that the instance had none. If a CRITICAL check comes with such a status and a new time, UNKNOWN->CRITICAL is mailed, but it does not count as having been UNKNOWN in between. So an instance that lost its state causes one more mail for a lasting CRITICAL.
* If the federated instance is one of two peers, a role change there can repeat one change with a new time. It is then mailed once more.
* The previous status is ignored for the checks of the instance's own federated endpoints and for its Prometheus alerts, as these can show the same change with a new time in every run. Their transitions are still found by comparing the status in two runs.

A transition into or out of CRITICAL that is not mailed yet is pending. It is saved in `notify_state.json` in `StateDir`, together with the last status of each check, before `state.json` is saved and before any mail is tried. It is mailed by the first run after the interval, even if the check has recovered by then. It is cleared only once a mail was delivered, so after a failed delivery the next run tries again, with or without batching. With `SMTPDisable`, every mail counts as delivered, so pending transitions are cleared without being mailed. The mail lists the transitions that the report below them does not show, with their time and output, under "CRITICAL changes not mailed yet", because a check that has recovered is in no other section. Any other mail sent in the meantime (`-force`, `-renotify` or for an `Immediate` check) reports and clears all pending transitions that are due, too. `-force` ignores the interval, `-renotify` does not.

A duplicate is better than a lost CRITICAL, so after a fault a transition can be mailed twice:

* A crash, or a failed save of `notify_state.json`, after a mail was delivered: the same transitions are mailed again.
* `notify_state.json` cannot be saved: new transitions are mailed in the same run, regardless of the interval (but not of a mute), as nothing would remember them if the check recovered. `state.json` keeps the old status of these checks. While the fault lasts, a check that stays in its new status is mailed in every run, and once more after the fault. If such a mail fails too and the check changes back before the next run, the transition is lost. The same goes for a check that is mailed as changed, but is back in its old status when saving works again: that it changed back is not mailed.
* `notify_state.json` cannot be read: it is left alone, and every run tries to read it again. Meanwhile, `notify_state.substitute.json` takes its place. It starts empty, so the first transition is mailed at once and the interval counts from there. The transitions that were pending in `notify_state.json` wait. Once it can be read again, the substitute is merged into it and removed. If the substitute cannot be read either, nothing is saved, as in the previous case.
* `notify_state.json` is corrupt: it is moved to a new file `notify_state.json.corrupt.*`, which is never overwritten or removed, and an empty state takes its place. The transitions that were pending in it are not mailed. The last statuses come from `state.json`.

Each of these faults is mailed, after the report. That a file cannot be read or cannot be saved is mailed at most once an hour each. This limit needs a stamp file in `StateDir`: where that cannot be written (e.g. the disk is full), the mail is repeated in every run.

### Prometheus Integration

Gogios can integrate with Prometheus to monitor active alerts. When configured, Gogios will fetch alerts from Prometheus Alertmanager and treat them as monitoring checks, converting Prometheus alerts into Gogios reports.

To enable Prometheus integration, add the following configuration parameters to your `gogios.json`:

```json
{
  "PrometheusHosts": ["localhost:9090"],
  "PrometheusTimeoutS": 2
}
```

* `PrometheusHosts`: An array of Prometheus API endpoints (e.g., `["prometheus.example.com:9090"]`). Multiple hosts can be specified for failover; Gogios will try each host in order until one responds successfully.
* `PrometheusTimeoutS`: The timeout in seconds for Prometheus API requests. Defaults to 2 seconds if not specified.

Prometheus alerts will be converted to Gogios checks with the naming convention `Prometheus: <alertname>`. The alert severity is mapped as follows:

* `critical` severity → Gogios CRITICAL status
* Any other severity → Gogios WARNING status

Firing alerts with the same name (e.g. for several instances, or with a warning and a critical threshold) share one check, which has the worst status of them. The order in which Prometheus returns the alerts does not matter. With more than one alert, the output has the severity of the worst one, the number of firing alerts and up to 5 summaries, the worst first and each cut to 200 characters. The output of a single alert is not cut:

```
DiskFull [critical]: /var is full on a.example.org
DiskFull [critical]: 7 firing: [critical] /var is full on a.example.org; [warning] / fills up on b.example.org; [warning] /home fills up on b.example.org; [warning] /usr fills up on c.example.org; [warning] /var fills up on c.example.org; and 2 more
```

An alert that starts or resolves without changing the worst status makes no transition. When the last critical alert resolves while a warning keeps firing, that is a change from CRITICAL to WARNING, and is mailed like any other change out of CRITICAL.

#### Watchdog Alert

Gogios includes special handling for the Prometheus Watchdog alert, which is typically configured to always fire. This alert serves as a health check for Alertmanager itself.

* **When Watchdog fires (expected behavior)**: Gogios reports it as OK status, confirming that Alertmanager is working properly.
* **When Watchdog is absent or not firing (unexpected)**: Gogios reports it as CRITICAL, alerting you that Alertmanager may not be functioning correctly.
* **When no Prometheus host answers the API**: Gogios reports the Watchdog as CRITICAL too (the Watchdog state cannot be confirmed) and the `Prometheus alerts` connection check as WARNING. Other `Prometheus: *` alerts keep their last known state and age into the stale section until the API answers again.

This ensures you are immediately notified if Alertmanager stops working, preventing a situation where alerts might not be delivered properly.

### Alert Suppression (OnlyIfNotExists)

Gogios supports suppressing alerts based on the presence of a file. This is useful for planned maintenance windows where you don't want to receive alerts for expected downtime (e.g., shutting down a Kubernetes cluster overnight).

When a suppression file exists and is recent (within the configured max age), alerts matching the suppression rule are completely excluded from email reports - they won't appear in status changed, unhandled alerts, stale alerts sections, or in the subject line counts.

#### Prometheus Alert Suppression

To suppress all Prometheus alerts during maintenance:

```json
{
  "PrometheusHosts": ["localhost:9090"],
  "PrometheusOnlyIfNotExists": "/tmp/k8s_maintenance",
  "PrometheusOnlyIfNotExistsMaxS": 86400
}
```

* `PrometheusOnlyIfNotExists`: Path to the suppression file. When this file exists and is recent, all Prometheus alerts are suppressed from email notifications.
* `PrometheusOnlyIfNotExistsMaxS`: Maximum age in seconds for the suppression file (default: 86400 = 24 hours). If the file is older than this, alerts are sent normally.

#### Per-Check Alert Suppression

Individual checks can also be suppressed:

```json
{
  "Checks": {
    "Check HTTPS myserver.example.com": {
      "Plugin": "/usr/local/libexec/nagios/check_http",
      "Args": ["-H", "myserver.example.com", "-S"],
      "OnlyIfNotExists": "/tmp/myserver_maintenance",
      "OnlyIfNotExistsMaxS": 3600
    }
  }
}
```

* `OnlyIfNotExists`: Path to the suppression file for this specific check.
* `OnlyIfNotExistsMaxS`: Maximum age in seconds for the suppression file. If set to 0 or omitted, uses the global `PrometheusOnlyIfNotExistsMaxS` value as default.

#### Usage Example

Before starting maintenance:
```bash
touch /tmp/k8s_maintenance
```

After maintenance is complete:
```bash
rm /tmp/k8s_maintenance
```

The file's modification time is checked against the max age, so even if you forget to remove the file, alerts will resume after the configured period.

A non-OK status that began while a suppression file hid it stays marked as hidden (`hidden` in the JSON report) until the check's status changes, even after the file is removed. Leaving a hidden status (e.g. the Watchdog or an f3s HTTPS check recovering the morning after an overnight shutdown) is not mailed immediately, since nobody was told about the problem in the first place. Entering CRITICAL from a hidden status still is. A status that stays CRITICAL after the unmute is listed as unhandled and re-notified by the `-renotify` run. A status that was already there when the suppression file appeared is not marked hidden: its CRITICAL may have been mailed, so its recovery is mailed as well.

A muted transition never becomes pending (see [Notification batching](#notification-batching-minnotifyintervals)) and bypasses nothing, not even for an `Immediate` check. A transition that was already pending when the suppression file appeared is not dropped, since it happened before the maintenance. It is held back while the check is suppressed, on a passive node as well, so it triggers no mail and is in no other mail, not even with `-force`, and is mailed after the unmute. As OK checks are never suppressed, a recovery during the mute ends this early: the pending transitions and the recovery are then mailed as usual. A check that is gone (e.g. a resolved Prometheus alert) stays held back until the unmute.

## Running Gogios

Now it is time to give it a first run. On OpenBSD, do:

```
doas -u _gogios /usr/local/bin/gogios -cfg /etc/gogios.json
```

To run Gogios via CRON on OpenBSD as the `gogios` user and check all services once per minute, follow these steps:

Type `doas crontab -e -u _gogios` and press Enter to open the crontab file for the `_gogios` user for editing and add the following lines to the crontab file:

```
*/5 8-22 * * * -s /usr/local/bin/gogios -cfg /etc/gogios.json
0 7 * * * /usr/local/bin/gogios -renotify -cfg /etc/gogios.json
0 3 * * 0 /usr/local/bin/gogios -force -cfg /etc/gogios.json
```

Gogios is now configured to run every five minutes from 8 AM to 10 PM via CRON as the `_gogios` user. It will execute checks and send monitoring status updates via email whenever a check status changes according to your configuration. Additionally, Gogios will run once at 7 AM every morning to re-notify all unhandled alerts as a reminder. Furthermore, Gogios will also run every Sunday morning at 3 AM and will send out a notification even if all checks are in the state OK, providing ensurance that the email server is still functional.

Runs are serialised by an exclusive lock on `StateDir/gogios.lock`, which records the holder's PID: a plain run skips while another run holds it (the running one checks anyway), while `-renotify` and `-force` wait for the lock up to `-lockwait` minutes (default 5), so their mail is not lost. The checks' `-timeout` (minutes, default 5) starts only once the lock is held, so waiting for a slow run does not time checks out. All state and report files are fsynced and replaced atomically, so the web server and the peer always read one complete version. Check output (from plugins, federated instances and the peer) is cleaned up where it enters the state: invalid UTF-8 and control characters other than tab and newline become U+FFFD, ANSI colour sequences are dropped and CR line ends become newlines. Offsetting the `-renotify` and `-force` minutes from the plain runs (e.g. `2 7 * * *`) keeps them from waiting at all.

No run can hold the lock for good: a plugin killed at its timeout is not waited for beyond a few seconds even when a child it forked keeps its output open, the mail delivery times out after 60 seconds, and a watchdog ends the process 2 minutes after `-timeout`. Should the lock still be held for longer than `-timeout` plus 7 minutes, every skipped run fails loudly instead: it prints the stuck PID to stderr, exits 1 and mails a warning (at most once an hour).

Notice the `-s` in the first CRON tab entry. This is incredibly useful for cron jobs that shouldn't run twice in parallel. If the job duration is longer than usual, you are ensured that it will never start a new instance until the previous one is done. This feature exists only in OpenBSD's CRON, so don't use it if you are using another OS.

### High-availability

To create a high-availability Gogios setup, you can install Gogios on two servers that will monitor each other using the NRPE (Nagios Remote Plugin Executor) plugin. By running Gogios in alternate CRON intervals on both servers, you can ensure that even if one server goes down, the other will continue monitoring your infrastructure and sending notifications.

* Install Gogios on both servers following the compilation and installation instructions provided earlier.
* Install the NRPE server (out of scope for this document) and plugin on both servers. This plugin allows you to execute Nagios check scripts on remote hosts.
* Configure Gogios on both servers to monitor each other using the NRPE plugin. Add a check to the Gogios configuration file (`/etc/gogios.json`) on both servers that uses the NRPE plugin to execute a check script on the other server. For example, if you have Server A and Server B, the configuration on Server A should include a check for Server B, and vice versa.
* Set up alternate CRON intervals on both servers. Configure the CRON job on Server A to run Gogios at minutes 0, 10, 20, ..., and on Server B to run at minutes 5, 15, 25, ... This will ensure that if one server goes down, the other server will continue monitoring and sending notifications. 
* Gogios doesn't support clustering. So it means when both servers are up, unhandled alerts will be notified via E-Mail twice; from each server once. That's the trade-off for simplicity. 
* There are plans to make it possible to execute certain checks only on certain nodes (e.g. on elected leader or master nodes). This is still in progress (check out my `Gorum` git project).

#### Peer failover (single active checker)

Alternatively, two Gogios instances can elect one checker between them. Set `PeerURL` to the other instance's JSON report (`.../index.json`) and `PeerPrimaryName` / `PeerSecondaryName` to the two hostnames (as `hostname` reports them). The DNS standby always runs the checks; the other node goes passive while the peer's report is fresh (`PeerStaleThresholdS`, default 600), advertises `checksActive`, and the standby answers ping or TCP 443. On any doubt it stays active.

The standby is taken, in order, from:

1. `DNSStandbyRecord` (e.g. `"standby.example.org"`): the peer whose address the record resolves to. Prefer this; it follows the live DNS.
2. `DNSStandbyFile` (default `/var/nsd/run/current_standby`): a file holding the standby's hostname.
3. Week parity: even week secondary, odd week primary.

A passive node mirrors the active peer's check state from the peer's JSON report into its own state and status pages, so both instances publish the same view (the peer's report as of its previous run, i.e. up to one cron interval behind), and a node that takes over starts from recent state. It runs only its host-local checks, marked `"Local": true` (disk, load, swap, ... of the node itself, which only that node can check), and mails only for those (plus everything with `-force`, and the transitions it recorded while it was active, see below). The active node merges the peer's host-local results from the peer's report (`host` in the JSON report), so both reports list the host checks of both nodes; a check is notified only by the node that ran it. When the peer's report goes stale or cannot be fetched, its host-local checks turn UNKNOWN (they keep their last result in the output), and the active node's own `Gogios peer host checks` check reports it: CRITICAL, and mailed, for a stale report or when the report could not be fetched in two runs in a row (a single failure is UNKNOWN). Host-local check names must differ between the peers (e.g. `Check Disk <hostname>`), and they should not depend on non-local checks.

Each node keeps its own pending transitions (see [Notification batching](#notification-batching-minnotifyintervals)); they are not exchanged between the peers. The node that recorded a transition mails it once it is due, also if it has become passive in the meantime, and mutes apply as on the active node. A passive node records new transitions only for its host-local checks; for all others it only follows the status in the peer's report, and compares with that when it takes over. So a transition that the new active node has seen itself, because it had not mirrored it yet, is mailed by both nodes. If a node never comes back, the transitions pending on it are not mailed. As the mirrored state can be one run old, a check that recovers on the old active node and fails again by the first run of the new one can look unchanged to the new one; that failure is then not mailed by itself.

# But why?

With experience in monitoring solutions like Nagios, Icinga, Prometheus and OpsGenie, I know that these tools often came with many features that I didn't necessarily need for personal use. Contact groups, host groups, check clustering, and the requirement of operating a DBMS and a WebUI added complexity and bloat to my monitoring setup.

My primary goal was to have a single email address for notifications and a simple mechanism to periodically execute standard Nagios check scripts and notify me of any state changes. I wanted the most minimalistic monitoring solution possible but wasn't satisfied with the available options.

This led me to create Gogios, a lightweight monitoring tool tailored to my specific needs. I chose the Go programming language for this project as it allowed me to refresh my Go programming skills and provided a robust platform for developing a fast and efficient monitoring tool.

Gogios eliminates unnecessary features and focuses on simplicity, providing a no-frills monitoring solution for small-scale self-hosted servers and virtual machines. The result is a tool that is easy to configure, set up, and maintain, ensuring that monitoring your resources is as hassle-free as possible.

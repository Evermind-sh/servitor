# Security policy

## Supported versions

Only the latest release receives fixes.

## Reporting a vulnerability

Report it privately through
[GitHub's private vulnerability reporting](https://github.com/Evermind-sh/servitor/security/advisories/new).
Don't open a public issue. Include the version, how to reproduce it and what it lets an attacker do. You will get a
reply within a week, and a fix or a plan once the report is confirmed.

Of most interest: anything that lets a feed, an archive or a network attacker install a release that was not signed by
a trusted key, write outside the install root, take a device backwards, or leave it without a working release.

## What to know when using it

- servitor trusts the keys in its trust list and nothing else. Keep signing keys off devices and out of repositories,
  give each product its own key, and protect the build machine that holds them.
- Hooks run with the updater's permissions. Their programs must be absolute paths that only a privileged user can
  write.
- Reports leave the device only when a product configures a DSN and sending. Messages are scrubbed of query strings,
  addresses, long keys and home folders, but check what your own hooks and apps log before turning reports on.

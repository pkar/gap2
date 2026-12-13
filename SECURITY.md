# Security

Report a hole privately: on GitHub, this repository's Security tab, then
"Report a vulnerability". Not in a public issue.

You get an answer within a week, and a fix or the reason there won't be
one before anything is made public. Only the latest release is fixed.

## What isn't a hole

- gap2 is a speaker on the network. By default it asks a sender for
  nothing, so anything that reaches the control port can pair and play.
  Choose who reaches it with `-interface`, `-listen` or a firewall.
- The pairings file holds the receiver's private key and the public keys
  of paired senders. gap2 writes it readable by its own user only: keep
  it that way.
- The FairPlay setup replies in `fpsetup.go` are fixed protocol bytes
  that every receiver sends. They aren't credentials.

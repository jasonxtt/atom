<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/logo/atom-wordmark-dark.svg">
    <img src="docs/assets/logo/atom-wordmark.svg" alt="atom" width="280">
  </picture>
</p>

<p align="center">
  A split-routing gateway that runs DNS and the proxy on one Linux box: DNS decides the exit, the proxy only carries it out.
</p>

<p align="center">
  <a href="https://github.com/jasonxtt/atom/releases/latest"><img src="https://img.shields.io/github/v/release/jasonxtt/atom?color=3557A8" alt="release"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/jasonxtt/atom?color=4CB8D8" alt="license"></a>
  <img src="https://img.shields.io/badge/platform-Debian%20%7C%20Ubuntu%20%7C%20Alpine-1F2552" alt="platform">
  <img src="https://img.shields.io/badge/arch-amd64%20%7C%20arm64-1F2552" alt="arch">
</p>

<p align="center">
  <a href="README.md">简体中文</a> · English
</p>

![Rules page](docs/assets/screenshots/rules.png)

> The panel and the detailed guides are in Chinese. This page is a summary.

## Why atom

In the usual DNS-plus-proxy setup, DNS decides domestic or foreign once, then the proxy core decides again with its own rules. Two rule sets to maintain, and they disagree. atom decides in one place:

- **One decision point.** For every domain, the DNS rule table decides: direct, a node group, or block. The proxy core follows that decision and never routes a second time.
- **One rule table.** Ordered, first match wins, drag to reorder. Domains no rule matches fall through to the built-in domestic/foreign split (geosite, geoip and learned domains).
- **One panel.** Nodes, groups, rules, connections, DNS upstreams and system settings in one web UI, no YAML.
- **Three proxy cores.** Switch between sing-box, sing-box (reF1nd) and mihomo in the panel. With sing-box (reF1nd) or mihomo you also get provider subscriptions and fallback / load-balance groups.
- **Proxied names never reach the domestic resolver.** A domain that hits a proxy rule gets a FakeIP right away and is resolved remotely by the node.
- **Install, upgrade and roll back from the browser.** One command starts a web wizard. Upgrades are signed, checked, and restored automatically when the new version fails its self-test.

## How it works

```text
client DNS ──> atomdns checks the rule table
                 ├─ direct   → domestic DNS → real IP
                 ├─ proxy    → group X → FakeIP, and tells the core to use X
                 ├─ block    → empty answer
                 └─ no match → domestic/foreign split → real IP, or FakeIP via Final

client traffic ──> nft transparent proxy ──> sing-box, sing-box (reF1nd) or mihomo ──> node / direct
```

Each FakeIP answer carries the chosen group to the proxy core in an EDNS0 option. When the connection arrives, the core maps the FakeIP back to the name and uses that binding directly, without running its own route rules.

## Quick start

A Debian 12+, Ubuntu 22.04+ or Alpine 3.19+ machine (x86_64 or aarch64, bare metal, VM, or LXC container including unprivileged Proxmox VE LXC), as root:

```bash
curl -fsSL https://github.com/jasonxtt/atom/releases/latest/download/install.sh | sudo bash
```

The script downloads and verifies the package, then starts a web wizard and prints its address and a 6-digit code. Open it in a browser and pick the topology, the proxy core, DNS and nodes. When the install finishes, the wizard takes you to the panel. If GitHub is unreachable, the script falls back to a mirror. On Alpine, run `apk add bash curl` first and use `bash` instead of `sudo bash`.

Then, on your **main router**:

1. Route the FakeIP range (default `198.18.0.0/15`) and any ranges you want proxied to atom's LAN IP.
2. Set the clients' DNS server to atom's LAN IP, usually in the router's DHCP settings.

For the two topologies (single-NIC side router and dual-NIC gateway), see [Install and connect](docs/guide/install.md).

### Docker and RouterOS

atom also runs as a container (single-NIC side router). Download `atom-<version>-container-{amd64,arm64}.tar` from the [Atom release channel](https://t.me/+G8jNQeGFNgE3YzZk) on Telegram: import it directly on RouterOS, or run `docker load -i <file>` first for Docker with macvlan. The container log shows the wizard's address and code. See [docs/guide/container.md](docs/guide/container.md) (Chinese) for the compose file and the RouterOS setup.

## Panel

| Overview | Node groups |
|---|---|
| ![Overview](docs/assets/screenshots/overview.png) | ![Node groups](docs/assets/screenshots/groups.png) |
| **Nodes** | **Connections** |
| ![Nodes](docs/assets/screenshots/nodes.jpg) | ![Connections](docs/assets/screenshots/connections.jpg) |
| **DNS** | **Settings** |
| ![DNS](docs/assets/screenshots/dns.jpg) | ![Settings](docs/assets/screenshots/settings.png) |

## Guides (Chinese)

| Guide | Contents |
|---|---|
| [Install and connect](docs/guide/install.md) | Requirements, the install wizard, the two topologies, main router setup |
| [Rules](docs/guide/rules.md) | Ways to create rules, conditions and actions, client strategies, mixed inbound rules, rulesets, when changes take effect |
| [DNS and domain learning](docs/guide/dns.md) | How a query is decided, polluted domain detection, domain learning and expiry, refresh, cache, upstream groups, statistics |
| [Nodes, groups and subscriptions](docs/guide/proxy.md) | Importing nodes, group types, quick groups by region or service, the Final group, mihomo subscriptions, switching cores, the DNS for node names |
| [Container](docs/guide/container.md) | Docker and RouterOS deployment, upgrades and limits |
| [Upgrade and maintenance](docs/guide/maintenance.md) | Panel upgrades, changing the network, uninstall, recovery, file locations |
| [FAQ](docs/guide/faq.md) | Devices that bypass the proxy, rule changes not taking effect, DoH and IPv6 |

## Repositories

| Repository | Contents |
|---|---|
| [jasonxtt/atom](https://github.com/jasonxtt/atom) (this one) | Installer, packaging, docs; pins the ones below as submodules |
| [jasonxtt/atom-core](https://github.com/jasonxtt/atom-core) (`atomdns/`) | atom branch of AtomDNS: DNS, rule table, nodes and groups, core config, management API, web UI |
| [jasonxtt/sing-box](https://github.com/jasonxtt/sing-box) (`sing-box/`) | sing-box v1.14.11 with the FakeIP outbound binding patch |
| [jasonxtt/sing-box](https://github.com/jasonxtt/sing-box), branch `atom/ref1nd` (`sing-box-ref1nd/`) | [reF1nd/sing-box](https://github.com/reF1nd/sing-box) v1.14.11-reF1nd with the same patch |
| [jasonxtt/mihomo](https://github.com/jasonxtt/mihomo) (`mihomo/`) | mihomo v1.19.36 with the same patch |

## Acknowledgements

atom is built on [AtomDNS](https://github.com/jasonxtt/atomdns), [MosDNS](https://github.com/IrineSistiana/mosdns) (and the split-routing setup of [yyysuo/mosdns](https://github.com/yyysuo/mosdns)), [sing-box](https://github.com/SagerNet/sing-box), [mihomo](https://github.com/MetaCubeX/mihomo), [meta-rules-dat](https://github.com/MetaCubeX/meta-rules-dat) and [sing-geosite](https://github.com/nekolsd/sing-geosite).

## License

[GPL-3.0](LICENSE). The atom-core, sing-box and mihomo forks are derivative works of AtomDNS (MosDNS), sing-box and mihomo, released under GPL-3.0 with their original copyright notices kept.

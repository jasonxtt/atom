#!/usr/bin/env python3
"""Publish Atom Linux offline packages to a Telegram channel via MTProto (Bot Token).

Telegram's hosted Bot HTTP API limits file uploads to 50 MB, while Atom Linux packages are
~58-65 MB. Using MTProto (Telethon) with a bot token supports up to 2 GB per file without
requiring a personal Telegram account or a self-hosted Bot API server.

Environment variables (or matching CLI flags):
  TG_API_ID     Telegram API ID from https://my.telegram.org
  TG_API_HASH   Telegram API hash from https://my.telegram.org
  TG_BOT_TOKEN  Bot token from @BotFather (add the bot as channel admin with post rights)
  TG_CHANNEL    Channel username (e.g. @atom_release) or numeric ID (e.g. -1001234567890)
"""

from __future__ import annotations

import argparse
import asyncio
import hashlib
import html
import os
import re
import sys
from pathlib import Path

PACKAGES = [
    ("amd64", "Debian / Ubuntu · x86_64 (amd64)", "tar -xzf {name} && sudo bash atom-{version}/install.sh"),
    ("arm64", "Debian / Ubuntu · ARM64 (aarch64)", "tar -xzf {name} && sudo bash atom-{version}/install.sh"),
    ("amd64-musl", "Alpine · x86_64 (amd64-musl)", "apk add bash && tar -xzf {name} && bash atom-{version}/install.sh"),
    ("arm64-musl", "Alpine · ARM64 (aarch64-musl)", "apk add bash && tar -xzf {name} && bash atom-{version}/install.sh"),
]

VERSION_RE = re.compile(r"^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$")
MAX_MESSAGE_LEN = 3900


def sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def format_size(size: int) -> str:
    return f"{size / (1024 * 1024):.1f} MB"


def load_expected_checksums(dist: Path) -> dict[str, str]:
    sums_file = dist / "SHA256SUMS"
    if not sums_file.is_file():
        return {}
    expected: dict[str, str] = {}
    for line in sums_file.read_text(encoding="utf-8").splitlines():
        parts = line.strip().split()
        if len(parts) >= 2:
            expected[parts[1].lstrip("*")] = parts[0].lower()
    return expected


def collect_packages(dist: Path, version: str) -> list[dict[str, object]]:
    expected = load_expected_checksums(dist)
    items: list[dict[str, object]] = []
    for suffix, label, cmd_tpl in PACKAGES:
        name = f"atom-{version}-linux-{suffix}.tar.gz"
        path = dist / name
        if not path.is_file():
            raise SystemExit(f"missing package: {path}")
        digest = sha256_file(path)
        if name in expected and expected[name] != digest:
            raise SystemExit(
                f"SHA-256 mismatch for {name}: got {digest}, expected {expected[name]}"
            )
        items.append(
            {
                "suffix": suffix,
                "label": label,
                "name": name,
                "cmd": cmd_tpl.format(name=name, version=version),
                "path": path,
                "size": path.stat().st_size,
                "sha256": digest,
            }
        )
    return items


def build_announcement(
    version: str, repo: str, items: list[dict[str, object]], notes_text: str
) -> str:
    tag = f"v{version}"
    release_url = f"https://github.com/{repo}/releases/tag/{tag}"

    header = f"<b>Atom {html.escape(tag)} 发布</b>\n\n"
    cmd_lines = "\n".join(
        f"• {html.escape(str(item['label']))}：\n"
        f"<pre><code class=\"language-bash\">{html.escape(str(item['cmd']))}</code></pre>"
        for item in items
    )
    usage = (
        "<b>怎么选包</b>（终端运行查看系统和架构）\n"
        "<pre><code class=\"language-bash\">uname -m &amp;&amp; grep ^ID= /etc/os-release</code></pre>\n"
        "• Debian / Ubuntu：<code>x86_64</code> 选 <code>amd64</code>，<code>aarch64</code> 选 <code>arm64</code>\n"
        "• Alpine：<code>x86_64</code> 选 <code>amd64-musl</code>，<code>aarch64</code> 选 <code>arm64-musl</code>\n\n"
        "<b>全新安装 / 旧版升级</b>（上传对应 <code>.tar.gz</code> 到机器后执行）\n"
        f"{cmd_lines}\n\n"
        "<b>面板离线升级</b>（v0.4.4 及以后版本）\n"
        "无需 SSH，进入面板「设置 → 系统 → 系统更新」→ 点「离线包升级」，直接上传对应平台的 <code>.tar.gz</code> 即可。\n\n"
    )
    sha_lines = [f"{item['suffix']}: {item['sha256']}" for item in items]
    checksums = "<b>SHA-256</b>\n<pre>" + html.escape("\n".join(sha_lines)) + "</pre>\n\n"
    footer = f'GitHub Release: <a href="{html.escape(release_url, quote=True)}">{html.escape(tag)}</a>'

    notes_block = ""
    cleaned_notes = notes_text.strip()
    if cleaned_notes:
        budget = MAX_MESSAGE_LEN - len(header) - len(usage) - len(checksums) - len(footer) - 64
        if budget > 120:
            excerpt = cleaned_notes
            if len(excerpt) > budget:
                excerpt = excerpt[: budget - 20].rstrip() + "\n…（完整说明见 GitHub Release）"
            notes_block = f"<b>更新说明</b>\n{html.escape(excerpt)}\n\n"

    return header + notes_block + usage + checksums + footer


def build_caption(version: str, item: dict[str, object]) -> str:
    return (
        f"<b>Atom v{html.escape(version)}</b> · {html.escape(str(item['label']))}\n"
        f"<pre><code class=\"language-bash\">{html.escape(str(item['cmd']))}</code></pre>\n"
        f"文件：<code>{html.escape(str(item['name']))}</code>（{format_size(int(item['size']))}）\n"
        f"SHA-256：<code>{html.escape(str(item['sha256']))}</code>"
    )


def parse_channel(raw: str) -> int | str:
    raw = raw.strip()
    if re.fullmatch(r"-?[0-9]+", raw):
        return int(raw)
    return raw


async def verify_auth(
    api_id: int,
    api_hash: str,
    bot_token: str,
    channel: int | str,
) -> None:
    try:
        from telethon import TelegramClient
        from telethon.sessions import MemorySession
    except ImportError as exc:
        raise SystemExit(
            "telethon is required: pip install telethon cryptg"
        ) from exc

    client = TelegramClient(MemorySession(), api_id, api_hash)
    await client.start(bot_token=bot_token)
    try:
        me = await client.get_me()
        entity = await client.get_entity(channel)
        perms = await client.get_permissions(entity, me)
        title = getattr(entity, "title", None) or getattr(entity, "username", str(channel))
        can_post = bool(getattr(perms, "post_messages", False))
        is_admin = bool(getattr(perms, "is_admin", False))
        print(f"Bot login OK: @{getattr(me, 'username', me.id)} (id={me.id})")
        print(f"Target channel OK: {title} (id={getattr(entity, 'id', 'unknown')})")
        print(f"Permissions: is_admin={is_admin}, post_messages={can_post}")
        if not is_admin or not can_post:
            raise SystemExit(
                "bot is missing admin post_messages permission on target channel"
            )
    finally:
        await client.disconnect()


async def publish(
    api_id: int,
    api_hash: str,
    bot_token: str,
    channel: int | str,
    announcement: str,
    version: str,
    items: list[dict[str, object]],
) -> None:
    try:
        from telethon import TelegramClient
        from telethon.sessions import MemorySession
    except ImportError as exc:
        raise SystemExit(
            "telethon is required: pip install telethon cryptg"
        ) from exc

    client = TelegramClient(MemorySession(), api_id, api_hash)
    await client.start(bot_token=bot_token)
    try:
        entity = await client.get_input_entity(channel)
        await client.send_message(
            entity,
            announcement,
            parse_mode="html",
            link_preview=False,
            silent=False,
        )
        print("Sent release announcement.")
        for item in items:
            path = item["path"]
            assert isinstance(path, Path)
            caption = build_caption(version, item)
            print(f"Uploading {path.name} ({format_size(int(item['size']))})...")
            await client.send_file(
                entity,
                file=str(path),
                caption=caption,
                parse_mode="html",
                force_document=True,
                silent=True,
            )
            print(f"Uploaded {path.name}.")
    finally:
        await client.disconnect()


def main() -> int:
    parser = argparse.ArgumentParser(description="Publish Atom Linux packages to Telegram channel")
    parser.add_argument("--dist", required=True, type=Path, help="Directory with release packages")
    parser.add_argument("--version", required=True, help="Atom version X.Y.Z")
    parser.add_argument("--notes", type=Path, help="Optional release notes file")
    parser.add_argument("--repo", default="jasonxtt/atom", help="GitHub owner/repo")
    parser.add_argument("--channel", default=os.environ.get("TG_CHANNEL", ""), help="Channel @username or ID")
    parser.add_argument("--api-id", default=os.environ.get("TG_API_ID", ""), help="Telegram API ID")
    parser.add_argument("--api-hash", default=os.environ.get("TG_API_HASH", ""), help="Telegram API hash")
    parser.add_argument("--bot-token", default=os.environ.get("TG_BOT_TOKEN", ""), help="Telegram Bot token")
    parser.add_argument("--dry-run", action="store_true", help="Verify files and print messages without sending")
    parser.add_argument("--check-auth", action="store_true", help="In --dry-run mode, also verify Telegram bot login and channel post permission without posting")
    args = parser.parse_args()

    version = args.version.lstrip("v")
    if not VERSION_RE.match(version):
        raise SystemExit(f"invalid version {args.version!r}; expected X.Y.Z")

    items = collect_packages(args.dist, version)
    notes_text = args.notes.read_text(encoding="utf-8") if args.notes and args.notes.is_file() else ""
    announcement = build_announcement(version, args.repo, items, notes_text)

    if args.dry_run:
        print("=== ANNOUNCEMENT ===")
        print(announcement)
        print("\n=== PACKAGES ===")
        for item in items:
            print(build_caption(version, item))
            print("---")
        if args.check_auth:
            missing = [
                name
                for name, val in [
                    ("TG_API_ID", args.api_id),
                    ("TG_API_HASH", args.api_hash),
                    ("TG_BOT_TOKEN", args.bot_token),
                    ("TG_CHANNEL", args.channel),
                ]
                if not str(val).strip()
            ]
            if missing:
                raise SystemExit(f"missing Telegram credentials: {', '.join(missing)}")
            print("\n=== TELEGRAM AUTH CHECK (READ-ONLY) ===")
            asyncio.run(
                verify_auth(
                    api_id=int(args.api_id),
                    api_hash=args.api_hash.strip(),
                    bot_token=args.bot_token.strip(),
                    channel=parse_channel(args.channel),
                )
            )
        return 0

    missing = [
        name
        for name, val in [
            ("TG_API_ID", args.api_id),
            ("TG_API_HASH", args.api_hash),
            ("TG_BOT_TOKEN", args.bot_token),
            ("TG_CHANNEL", args.channel),
        ]
        if not str(val).strip()
    ]
    if missing:
        raise SystemExit(f"missing Telegram credentials: {', '.join(missing)}")

    asyncio.run(
        publish(
            api_id=int(args.api_id),
            api_hash=args.api_hash.strip(),
            bot_token=args.bot_token.strip(),
            channel=parse_channel(args.channel),
            announcement=announcement,
            version=version,
            items=items,
        )
    )
    return 0


if __name__ == "__main__":
    sys.exit(main())

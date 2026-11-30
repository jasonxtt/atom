#!/usr/bin/env python3
"""Publish Atom Linux and container offline packages to a Telegram channel via MTProto (Bot Token).

Telegram's hosted Bot HTTP API limits file uploads to 50 MB, while Atom Linux packages are
~58-65 MB and container tars are ~255 MB. Using MTProto (Telethon) with a bot token supports
up to 2 GB per file without requiring a personal Telegram account or a self-hosted Bot API server.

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

LINUX_PACKAGES = [
    ("amd64", "Linux（Debian / Ubuntu）· x86_64", "tar -xzf {name} && sudo bash atom-{version}/install.sh"),
    ("arm64", "Linux（Debian / Ubuntu）· ARM64", "tar -xzf {name} && sudo bash atom-{version}/install.sh"),
    ("amd64-musl", "Linux（Alpine）· x86_64", "apk add bash && tar -xzf {name} && bash atom-{version}/install.sh"),
    ("arm64-musl", "Linux（Alpine）· ARM64", "apk add bash && tar -xzf {name} && bash atom-{version}/install.sh"),
]

CONTAINER_PACKAGES = [
    ("amd64", "RouterOS 容器 · x86_64"),
    ("arm64", "RouterOS 容器 · ARM64"),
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


def parse_checksum_lines(text: str, expected: dict[str, str]) -> None:
    for line in text.splitlines():
        parts = line.strip().split()
        if len(parts) >= 2:
            expected[parts[1].lstrip("*")] = parts[0].lower()


def load_expected_checksums(dist: Path, version: str) -> dict[str, str]:
    expected: dict[str, str] = {}
    sums_file = dist / "SHA256SUMS"
    if sums_file.is_file():
        parse_checksum_lines(sums_file.read_text(encoding="utf-8"), expected)
    for arch, _ in CONTAINER_PACKAGES:
        sha_file = dist / f"atom-{version}-container-{arch}.tar.sha256"
        if sha_file.is_file():
            parse_checksum_lines(sha_file.read_text(encoding="utf-8"), expected)
    return expected


def collect_packages(dist: Path, version: str) -> list[dict[str, object]]:
    expected = load_expected_checksums(dist, version)
    items: list[dict[str, object]] = []

    for suffix, label, cmd_tpl in LINUX_PACKAGES:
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
                "kind": "linux",
                "key": f"linux-{suffix}",
                "suffix": suffix,
                "label": label,
                "name": name,
                "cmd": cmd_tpl.format(name=name, version=version),
                "path": path,
                "size": path.stat().st_size,
                "sha256": digest,
            }
        )

    for arch, label in CONTAINER_PACKAGES:
        name = f"atom-{version}-container-{arch}.tar"
        path = dist / name
        if not path.is_file():
            raise SystemExit(f"missing container package: {path}")
        digest = sha256_file(path)
        if name in expected and expected[name] != digest:
            raise SystemExit(
                f"SHA-256 mismatch for {name}: got {digest}, expected {expected[name]}"
            )
        items.append(
            {
                "kind": "container",
                "key": f"container-{arch}",
                "suffix": arch,
                "label": label,
                "name": name,
                "cmd": "",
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
    usage = (
        "<b>安装与升级</b>\n"
        f"• Linux / LXC 全新安装或升级：解压对应 <code>.tar.gz</code> 后执行 <code>sudo bash atom-{html.escape(version)}/install.sh</code>（Alpine 需先 <code>apk add bash</code>）\n"
        "• 面板离线升级（v0.4.4+）：「设置 → 系统 → 系统更新 → 离线包升级」直接上传对应 <code>.tar.gz</code>\n"
        "• RouterOS 容器（7.21+）：上传对应 <code>.tar</code> 至数据盘后用 <code>/container add file=...</code> 导入，数据卷挂载 <code>/opt/atom/data</code>\n\n"
    )
    sha_lines = [f"{item['key']}: {item['sha256']}" for item in items]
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
    if item["kind"] == "container":
        name = str(item["name"])
        return (
            f"<b>Atom v{html.escape(version)}</b> · {html.escape(str(item['label']))}\n"
            f"<pre><code class=\"language-text\">/container add file=&lt;路径&gt;/{html.escape(name)} interface=atom root-dir=&lt;路径&gt;/atom mountlists=atom logging=yes start-on-boot=yes</code></pre>\n"
            f"数据卷挂载：<code>/opt/atom/data</code>\n"
            f"文件：<code>{html.escape(name)}</code>（{format_size(int(item['size']))}）\n"
            f"SHA-256：<code>{html.escape(str(item['sha256']))}</code>"
        )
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
    parser = argparse.ArgumentParser(
        description="Publish Atom Linux and container packages to Telegram channel"
    )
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

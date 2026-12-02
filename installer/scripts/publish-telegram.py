#!/usr/bin/env python3
"""Publish Atom Linux and RouterOS container packages to a Telegram channel via MTProto (Bot Token).

Telegram's hosted Bot HTTP API limits file uploads to 50 MB, while Atom Linux packages are
~58-65 MB and container tars are ~255 MB. Using MTProto (Telethon) with a bot token supports
up to 2 GB per file without requiring a personal Telegram account or a self-hosted Bot API server.

All packages and the release summary are sent together as a single Telegram document album
message (no per-file captions, no SHA-256 text in the post; checksums are still verified locally
before uploading).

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

LINUX_SUFFIXES = ("amd64", "amd64-v3", "arm64", "amd64-musl", "amd64-v3-musl", "arm64-musl")
CONTAINER_ARCHES = ("amd64", "arm64")

VERSION_RE = re.compile(r"^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$")
TAG_RE = re.compile(r"<[^>]+>")
# Telegram limits media/album captions to 1024 parsed characters.
MAX_CAPTION_LEN = 1000


def sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def format_size(size: int) -> str:
    return f"{size / (1024 * 1024):.1f} MB"


def parsed_text_len(html_text: str) -> int:
    return len(html.unescape(TAG_RE.sub("", html_text)))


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
    for arch in CONTAINER_ARCHES:
        sha_file = dist / f"atom-{version}-container-{arch}.tar.sha256"
        if sha_file.is_file():
            parse_checksum_lines(sha_file.read_text(encoding="utf-8"), expected)
    return expected


def collect_packages(dist: Path, version: str) -> list[dict[str, object]]:
    expected = load_expected_checksums(dist, version)
    names = [f"atom-{version}-linux-{s}.tar.gz" for s in LINUX_SUFFIXES] + [
        f"atom-{version}-container-{a}.tar" for a in CONTAINER_ARCHES
    ]
    items: list[dict[str, object]] = []
    for name in names:
        path = dist / name
        if not path.is_file():
            raise SystemExit(f"missing package: {path}")
        digest = sha256_file(path)
        if name in expected and expected[name] != digest:
            raise SystemExit(
                f"SHA-256 mismatch for {name}: got {digest}, expected {expected[name]}"
            )
        items.append({"name": name, "path": path, "size": path.stat().st_size})
    return items


def build_caption(version: str, repo: str, notes_text: str) -> str:
    tag = f"v{version}"
    release_url = f"https://github.com/{repo}/releases/tag/{tag}"

    header = f"<b>Atom {html.escape(tag)} 发布</b>\n\n"
    footer = f'GitHub Release: <a href="{html.escape(release_url, quote=True)}">{html.escape(tag)}</a>'

    notes_block = ""
    cleaned_notes = notes_text.strip()
    if cleaned_notes:
        prefix = "<b>更新说明</b>\n"
        suffix = "\n\n"
        fixed_len = parsed_text_len(header + prefix + suffix + footer)
        budget = MAX_CAPTION_LEN - fixed_len
        if budget > 40:
            excerpt = cleaned_notes
            if len(excerpt) > budget:
                excerpt = excerpt[: budget - 16].rstrip() + "\n…（完整说明见 Release）"
            notes_block = f"{prefix}{html.escape(excerpt)}{suffix}"

    return header + notes_block + footer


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
    caption: str,
    items: list[dict[str, object]],
) -> None:
    try:
        from telethon import TelegramClient, types
        from telethon.sessions import MemorySession
    except ImportError as exc:
        raise SystemExit(
            "telethon is required: pip install telethon cryptg"
        ) from exc

    client = TelegramClient(MemorySession(), api_id, api_hash)
    await client.start(bot_token=bot_token)
    try:
        entity = await client.get_input_entity(channel)
        media = []
        for idx, item in enumerate(items, 1):
            path = item["path"]
            assert isinstance(path, Path)
            print(
                f"[{idx}/{len(items)}] Uploading {path.name} ({format_size(int(item['size']))})...",
                flush=True,
            )
            uploaded = await client.upload_file(
                str(path),
                file_name=path.name,
                part_size_kb=512,
            )
            mime = "application/gzip" if path.name.endswith(".gz") else "application/x-tar"
            media.append(
                types.InputMediaUploadedDocument(
                    file=uploaded,
                    mime_type=mime,
                    attributes=[types.DocumentAttributeFilename(file_name=path.name)],
                )
            )
            print(f"[{idx}/{len(items)}] Uploaded {path.name}.", flush=True)

        # Document albums render the caption of the last item below the entire group;
        # leaving all other items empty keeps individual files free of side captions.
        captions = [""] * (len(media) - 1) + [caption]
        await client.send_file(
            entity,
            file=media,
            caption=captions,
            parse_mode="html",
            silent=False,
        )
        print(f"Sent single album message with {len(media)} files and release notes.")
    finally:
        await client.disconnect()


def main() -> int:
    parser = argparse.ArgumentParser(
        description="Publish Atom Linux and RouterOS container packages to Telegram channel as a single album"
    )
    parser.add_argument("--dist", required=True, type=Path, help="Directory with release packages")
    parser.add_argument("--version", required=True, help="Atom version X.Y.Z")
    parser.add_argument("--notes", type=Path, help="Optional release notes file")
    parser.add_argument("--repo", default="jasonxtt/atom", help="GitHub owner/repo")
    parser.add_argument("--channel", default=os.environ.get("TG_CHANNEL", ""), help="Channel @username or ID")
    parser.add_argument("--api-id", default=os.environ.get("TG_API_ID", ""), help="Telegram API ID")
    parser.add_argument("--api-hash", default=os.environ.get("TG_API_HASH", ""), help="Telegram API hash")
    parser.add_argument("--bot-token", default=os.environ.get("TG_BOT_TOKEN", ""), help="Telegram Bot token")
    parser.add_argument("--dry-run", action="store_true", help="Verify files and print message without sending")
    parser.add_argument("--check-auth", action="store_true", help="In --dry-run mode, also verify Telegram bot login and channel post permission without posting")
    args = parser.parse_args()

    version = args.version.lstrip("v")
    if not VERSION_RE.match(version):
        raise SystemExit(f"invalid version {args.version!r}; expected X.Y.Z")

    items = collect_packages(args.dist, version)
    notes_text = args.notes.read_text(encoding="utf-8") if args.notes and args.notes.is_file() else ""
    caption = build_caption(version, args.repo, notes_text)

    if args.dry_run:
        print("=== ALBUM FILES (no per-file captions) ===")
        for item in items:
            print(f"- {item['name']} ({format_size(int(item['size']))})")
        print(f"\n=== ALBUM CAPTION ({parsed_text_len(caption)} chars) ===")
        print(caption)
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
            caption=caption,
            items=items,
        )
    )
    return 0


if __name__ == "__main__":
    sys.exit(main())

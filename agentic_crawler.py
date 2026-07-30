"""
agentic_crawler.py

A self-learning article extractor.

Workflow:
  1. Given a URL, check ChromaDB for a stored extraction pattern for that
     domain. If found and it passes quality checks -> use it (no LLM).
  2. If missing or stale -> find candidate content blocks generically,
     ask a local LLM (LM Studio) which block is the article, validate the
     pick, and store the pattern in ChromaDB for next time.
  3. The system gets cheaper and faster the more it crawls: first visit
     to a domain costs one LLM call, subsequent visits cost zero.

Requirements:
  pip install requests beautifulsoup4 lxml openai chromadb

  Plus LM Studio running locally with a small non-reasoning instruct
  model loaded (e.g. Qwen2.5-3B-Instruct) and the server started
  (Developer tab -> Start Server, default http://localhost:1234).

Usage:
  python agentic_crawler.py <url> [<url> ...]   extract articles
  python agentic_crawler.py --flush             wipe the pattern database
  python agentic_crawler.py --list              show stored patterns
  python agentic_crawler.py --force <url>       ignore cache, re-learn
"""

import argparse
import gc
import json
import os
import re
import shutil
import sys
from urllib.parse import urlparse

import chromadb
import requests
from bs4 import BeautifulSoup
from openai import OpenAI

# ----------------------------------------------------------------------
# Configuration
# ----------------------------------------------------------------------

DB_PATH = "./pattern_db"
LM_STUDIO_URL = "http://localhost:1234/v1"

SIMPLE_HEADERS = {"User-Agent": "Mozilla/5.0"}

# Full browser headers for bot-walled sites.
# NOTE: no "br" (brotli) in Accept-Encoding — if the server replies with
# brotli and the brotli package isn't installed, requests returns raw
# compressed garbage bytes instead of HTML.
BROWSER_HEADERS = {
    "User-Agent": (
        "Mozilla/5.0 (Windows NT 10.0; Win64; x64) "
        "AppleWebKit/537.36 (KHTML, like Gecko) "
        "Chrome/126.0.0.0 Safari/537.36"
    ),
    "Accept": "text/html,application/xhtml+xml,application/xml;q=0.9,"
              "image/avif,image/webp,*/*;q=0.8",
    "Accept-Language": "en-US,en;q=0.9",
    "Accept-Encoding": "gzip, deflate",
    "Referer": "https://www.google.com/",
    "DNT": "1",
    "Connection": "keep-alive",
    "Upgrade-Insecure-Requests": "1",
}

# ----------------------------------------------------------------------
# Fetching
# ----------------------------------------------------------------------


def open_url(url):
    """
    Try the plain UA first (works on most sites). Only if the server
    answers 403 Forbidden, escalate to full browser headers.
    """
    if not re.match(r"^https?://", url):
        url = "https://" + url
    try:
        r = requests.get(url, headers=SIMPLE_HEADERS, timeout=30)
        r.raise_for_status()
        return BeautifulSoup(r.text, "lxml")
    except requests.HTTPError as e:
        if e.response is not None and e.response.status_code == 403:
            print("    403 with plain UA — retrying with browser headers...")
            r = requests.get(url, headers=BROWSER_HEADERS, timeout=30)
            r.raise_for_status()
            return BeautifulSoup(r.text, "lxml")
        raise


# ----------------------------------------------------------------------
# Candidate detection (generic, site-agnostic)
# ----------------------------------------------------------------------


def find_candidates(soup, min_words=80):
    raw = []
    for node in soup.find_all(["div", "section", "article"]):
        ps = node.find_all("p")
        if len(ps) < 2:
            continue
        text = "\n".join(p.get_text(" ", strip=True) for p in ps)
        if len(text.split()) < min_words:
            continue
        raw.append({
            "node": node,
            "paragraphs": len(ps),
            "words": len(text.split()),
            "classes": " ".join(node.get("class", [])),
            "id": node.get("id", ""),
            "preview": text[:400],
        })

    # keep only innermost containers (drop wrappers containing a candidate)
    nodes = [c["node"] for c in raw]
    candidates = [
        c for c in raw
        if not any(
            other is not c["node"] and other in c["node"].descendants
            for other in nodes
        )
    ]
    candidates.sort(key=lambda c: c["words"], reverse=True)
    return candidates[:12]  # cap so the LLM prompt stays small


def _css_escape(token):
    """
    Escape a raw class/id token so it's treated as a literal string by
    the CSS selector engine, not parsed as selector syntax. Needed for
    Tailwind-style utility classes like 'sm:gap-6' or 'hover:bg-blue-600'
    — the colon would otherwise be read as the start of a pseudo-class
    (':hover', ':nth-child()', ...) and raise SelectorSyntaxError.
    """
    return re.sub(r"([^a-zA-Z0-9_-])", r"\\\1", token)


def best_selector(node, soup):
    """
    Build a CSS selector preferring RARE classes (semantic ones like
    story-section) over ubiquitous utility ones (like animate-box).
    """
    node_id = node.get("id", "")
    if node_id:
        return f"#{_css_escape(node_id)}"
    classes = node.get("class", [])
    if not classes:
        return node.name
    # Count via BeautifulSoup's own class matching, not soup.select() —
    # find_all(class_=...) does a literal attribute match and never
    # touches the CSS selector parser, so odd characters are harmless here.
    counts = {c: len(soup.find_all(class_=c)) for c in classes}
    best = min(classes, key=lambda c: counts[c])
    sel = f"{node.name}.{_css_escape(best)}"
    # if even the rarest class is common, use the full class chain
    if len(soup.select(sel)) <= 3:
        return sel
    return node.name + "." + ".".join(_css_escape(c) for c in classes)


# ----------------------------------------------------------------------
# Extraction + quality validation
# ----------------------------------------------------------------------


def extract_with_selector(soup, selector, min_words=80, min_paras=2,
                          max_link_ratio=0.4):
    """
    Try to extract article text using a CSS selector.
    Returns the body text if it passes quality checks, else None.
    """
    try:
        node = soup.select_one(selector)
    except Exception:
        return None  # invalid selector syntax
    if node is None:
        return None

    ps = node.find_all("p")
    if len(ps) < min_paras:
        return None

    text = "\n\n".join(p.get_text(" ", strip=True) for p in ps)
    if len(text.split()) < min_words:
        return None

    # link-junk check: nav/related-links boxes are mostly <a> text
    total = len(node.get_text(strip=True))
    link_text = sum(len(a.get_text(strip=True)) for a in node.find_all("a"))
    if total > 0 and link_text / total > max_link_ratio:
        return None

    return text


# ----------------------------------------------------------------------
# ChromaDB pattern store (one definition per domain)
# ----------------------------------------------------------------------


class PatternStore:
    def __init__(self, path=DB_PATH, collection="site_patterns"):
        self.client = chromadb.PersistentClient(path=path)
        self.col = self.client.get_or_create_collection(
            name=collection,
            metadata={"hnsw:space": "cosine"},
        )

    def get(self, domain):
        res = self.col.get(ids=[domain])
        if res["documents"]:
            return res["documents"][0]
        return None

    def save(self, domain, selector, source_url):
        self.col.upsert(
            ids=[domain],
            documents=[selector],
            metadatas=[{"domain": domain, "learned_from": source_url}],
        )

    def delete(self, domain):
        try:
            self.col.delete(ids=[domain])
        except Exception:
            pass

    def list_all(self):
        res = self.col.get()
        return list(zip(res["ids"], res["documents"]))


def flush_db(db_path=DB_PATH):
    """Delete the entire pattern database (closes open handles first)."""
    try:
        import chromadb
        chromadb.api.client.SharedSystemClient._identifier_to_system.clear()
    except Exception:
        pass
    gc.collect()
    if os.path.exists(db_path):
        shutil.rmtree(db_path)
        print(f"Deleted {db_path} — database flushed.")
    else:
        print("No existing database found.")


# ----------------------------------------------------------------------
# LLM oracle (LM Studio, local, non-reasoning instruct model)
# ----------------------------------------------------------------------


def ask_llm_for_pattern(candidates, base_url=LM_STUDIO_URL):
    client = OpenAI(base_url=base_url, api_key="lm-studio")

    prompt = (
        "Below are summaries of candidate content blocks from a news page.\n"
        "Exactly one candidate is the real article body — the main news "
        "story, not a sidebar, comments section, or related-links box.\n\n"
    )
    for i, c in enumerate(candidates):
        prompt += (
            f"\nCandidate {i}\n"
            f"Paragraphs: {c['paragraphs']}\n"
            f"Words: {c['words']}\n"
            f"Classes: {c['classes']}\n"
            f"ID: {c['id']}\n"
            f"Preview: {c['preview']}\n"
            "--------------------\n"
        )
    prompt += (
        '\nAnswer with JSON only, in this exact format: {"candidate": N}\n'
        "where N is the candidate number. No explanation.\n"
    )

    try:
        models = client.models.list().data
    except Exception as e:
        raise RuntimeError(
            "Could not reach LM Studio. Make sure it's running and the "
            f"server is started (Developer tab -> Start Server). {e}"
        ) from e
    if not models:
        raise RuntimeError("LM Studio is reachable but no model is loaded.")

    # Pre-fill the assistant turn: the model MUST complete JSON immediately.
    # This is what stops reasoning models from looping forever — there is
    # no room for a think block before the answer.
    messages = [
        {"role": "user", "content": prompt},
        {"role": "assistant", "content": '{"candidate":'},
    ]

    resp = client.chat.completions.create(
        model=models[0].id,
        temperature=0,
        max_tokens=16,  # answer is just a number + closing brace
        messages=messages,
    )
    txt = resp.choices[0].message.content or ""
    full = '{"candidate":' + txt
    m = re.match(r'\{"candidate":\s*(\d+)\s*\}', full)
    if not m:
        raise RuntimeError(f"Could not parse model reply. Raw: {txt!r}")

    idx = int(m.group(1))
    if not (0 <= idx < len(candidates)):
        raise RuntimeError(f"Model returned an out-of-range candidate: {idx}")
    return idx


# ----------------------------------------------------------------------
# Orchestrator: cache first, learn on miss/failure
# ----------------------------------------------------------------------


def run(url, base_url=LM_STUDIO_URL, store=None, force_learn=False):
    if store is None:
        store = PatternStore()

    parsed = urlparse(url if re.match(r"^https?://", url) else "https://" + url)
    domain = parsed.netloc.lower().removeprefix("www.")

    print(f"[1] Opening: {url}")
    try:
        soup = open_url(url)
    except requests.HTTPError as e:
        print(f"    Site refused the request: {e}")
        print("    (Bot protection. This site may need curl_cffi or a "
              "real browser.)")
        return None
    except requests.RequestException as e:
        print(f"    Network error: {e}")
        return None

    # sanity check: real article page, or wall/interstitial?
    if len(soup.find_all("p")) < 2:
        print("    Page has almost no paragraph content — likely a consent "
              "wall or JS-gated page. Not learning from this.")
        return None

    # ---- fast path: cached pattern, zero LLM cost ---------------------
    cached = None if force_learn else store.get(domain)
    if cached:
        print(f"[2] Found stored definition for {domain}: {cached}")
        body = extract_with_selector(soup, cached)
        if body:
            print("    Cached pattern worked — no LLM call needed.")
            _display(body, cached, source="cache")
            return {"selector": cached, "body": body, "source": "cache"}
        print("    Cached pattern FAILED validation — re-learning...")
    else:
        print(f"[2] No stored definition for {domain}.")

    # ---- slow path: LLM learns the pattern ----------------------------
    print("[3] Scanning DOM for candidate content blocks...")
    candidates = find_candidates(soup)
    if not candidates:
        print("No candidates found on this page.")
        return None
    print(f"    Found {len(candidates)} candidate block(s).")

    print("[4] Asking the LLM which candidate is the article...")
    idx = ask_llm_for_pattern(candidates, base_url=base_url)
    chosen = candidates[idx]
    node = chosen["node"]
    selector = best_selector(node, soup)
    print(f"    LLM picked candidate {idx} -> pattern: {selector}")

    body = extract_with_selector(soup, selector)
    if body is None:
        # don't poison the DB with a definition our own quality gate rejects
        print("    WARNING: LLM pick failed validation — NOT saving to DB.")
        body = "\n\n".join(
            p.get_text(" ", strip=True) for p in node.find_all("p")
        )
        _display(body, selector, source="llm (unsaved)")
        return {"selector": selector, "body": body, "source": "llm-unsaved"}

    store.save(domain, selector, source_url=url)
    print(f"[5] Saved definition for {domain} to ChromaDB.")
    _display(body, selector, source="llm-learned")
    return {"selector": selector, "body": body, "source": "llm-learned"}


def _display(body, selector, source):
    print("\n" + "=" * 80)
    print(f"EXTRACTED ARTICLE   (via {source})")
    print("=" * 80)
    print(body)
    print("\n" + "=" * 80)
    print("PATTERN USED:", selector)
    print("=" * 80)


# ----------------------------------------------------------------------
# CLI entry point
# ----------------------------------------------------------------------


def main():
    ap = argparse.ArgumentParser(
        description="Self-learning article extractor (ChromaDB + LM Studio)."
    )
    ap.add_argument("urls", nargs="*", help="Article URLs to extract")
    ap.add_argument("--flush", action="store_true",
                    help="wipe the pattern database and exit")
    ap.add_argument("--list", action="store_true",
                    help="list stored domain patterns and exit")
    ap.add_argument("--force", action="store_true",
                    help="ignore cached patterns, force re-learning")
    ap.add_argument("--base-url", default=LM_STUDIO_URL,
                    help=f"LM Studio server URL (default {LM_STUDIO_URL})")
    ap.add_argument("--db", default=DB_PATH,
                    help=f"pattern database path (default {DB_PATH})")
    args = ap.parse_args()

    if args.flush:
        flush_db(args.db)
        return

    store = PatternStore(path=args.db)

    if args.list:
        rows = store.list_all()
        if not rows:
            print("No patterns stored.")
        for domain, selector in sorted(rows):
            print(f"  {domain:40s} -> {selector}")
        return

    if not args.urls:
        ap.print_help()
        return

    for url in args.urls:
        run(url, base_url=args.base_url, store=store,
            force_learn=args.force)
        print()


if __name__ == "__main__":
    main()

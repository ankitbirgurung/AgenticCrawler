"""
search_agent.py

Complete agentic harness:
  1. Search: DDG library → DDG HTML → Bing HTML
     With --news: DDG News → Bing News (with auto query relaxation)
  2. agentic_crawler.run() for extraction (cache-first, LLM-learned on miss)
  3. Local-LLM summarizer (via LM Studio's OpenAI-compatible API)
  4. Fallback: when extraction fails (JS wall), use search snippet.

Requirements:
  pip install ddgs requests beautifulsoup4 lxml openai chromadb

Usage:
  python search_agent.py "Balen Shah Saptari incident" --news
  python search_agent.py "Balen Shah" --news --freshness w --max-results 10
  python search_agent.py "query" --news --freshness d --json out.json
"""

import argparse
import json
import os
import re
import sys
import time
from datetime import datetime
from urllib.parse import quote_plus, parse_qs, urlparse as url_parse

import requests
from bs4 import BeautifulSoup

try:
    from ddgs import DDGS
except ImportError:
    try:
        from duckduckgo_search import DDGS
    except ImportError:
        raise SystemExit("Install with: pip install ddgs")

from openai import OpenAI
from agentic_crawler import run, PatternStore, LM_STUDIO_URL

# ---------------------------------------------------------------------------
# Shared headers
# ---------------------------------------------------------------------------

BROWSER_UA = (
    "Mozilla/5.0 (Windows NT 10.0; Win64; x64) "
    "AppleWebKit/537.36 (KHTML, like Gecko) "
    "Chrome/126.0.0.0 Safari/537.36"
)

BROWSER_HEADERS = {
    "User-Agent": BROWSER_UA,
    "Accept": "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
    "Accept-Language": "en-US,en;q=0.9",
}


# ---------------------------------------------------------------------------
# Multi-backend WEB search
# ---------------------------------------------------------------------------

def ddg_web_search(query, max_results=10, retries=3):
    for attempt in range(retries):
        try:
            res = DDGS().text(
                query, region="wt-wt", safesearch="off",
                max_results=max_results,
            )
            if res:
                print(f"[search] DDG library: {len(res)} (attempt {attempt+1})")
                return res
            print(f"[search] DDG library: 0 (attempt {attempt+1})")
        except Exception as e:
            print(f"[search] DDG library error: {e} (attempt {attempt+1})")
        time.sleep(2 * (attempt + 1))

    print("[search] Trying DDG HTML scrape...")
    out = _ddg_html_scrape(query, max_results)
    if out:
        return out

    print("[search] Falling back to Bing web...")
    return _bing_web_scrape(query, max_results)


def _ddg_html_scrape(query, max_results=10):
    url = "https://html.duckduckgo.com/html/"
    data = {"q": query, "b": ""}
    headers = {**BROWSER_HEADERS, "Referer": "https://duckduckgo.com/"}
    try:
        r = requests.post(url, data=data, headers=headers, timeout=20)
        r.raise_for_status()
    except Exception as e:
        print(f"[search] DDG HTML: {e}")
        return []
    soup = BeautifulSoup(r.text, "lxml")
    results = []
    for a in soup.select("a.result__a"):
        href = a.get("href", "")
        if "uddg=" in href:
            qs = parse_qs(url_parse(href).query)
            href = qs.get("uddg", [href])[0]
        title = a.get_text(strip=True)
        if title and href.startswith("http"):
            results.append({"title": title, "href": href})
        if len(results) >= max_results:
            break
    print(f"[search] DDG HTML: {len(results)}")
    return results


def _bing_web_scrape(query, max_results=10):
    url = f"https://www.bing.com/search?q={quote_plus(query)}&count={max_results}"
    try:
        r = requests.get(url, headers=BROWSER_HEADERS, timeout=20)
        r.raise_for_status()
    except Exception as e:
        print(f"[search] Bing web: {e}")
        return []
    soup = BeautifulSoup(r.text, "lxml")
    results = []
    for li in soup.select("li.b_algo"):
        a = li.select_one("h2 a")
        if a and a.get("href") and a["href"].startswith("http"):
            results.append({"title": a.get_text(strip=True), "href": a["href"]})
        if len(results) >= max_results:
            break
    if not results:
        for a in soup.select("h2 a[href]"):
            if a["href"].startswith("http"):
                results.append({"title": a.get_text(strip=True), "href": a["href"]})
            if len(results) >= max_results:
                break
    print(f"[search] Bing web: {len(results)}")
    return results


# ---------------------------------------------------------------------------
# NEWS search
# ---------------------------------------------------------------------------

def _has_no_results(soup):
    no = soup.select_one("div.no-result-message, div.nf")
    if no and "didn't find" in no.get_text().lower():
        return True
    core = soup.select_one("div.news_core_mainline, div.news_core")
    if core and len(core.find_all("a", href=True)) == 0:
        return True
    return False


def _extract_bing_news_links(soup, max_results=10):
    results = []
    for card in soup.select("div.news-card, div.news_card"):
        a = card.select_one("a.title, a[href]")
        if not a:
            continue
        href = a.get("href", "")
        title = a.get_text(strip=True)
        source_el = card.select_one("div.source, span.source, div.caption")
        source = source_el.get_text(strip=True) if source_el else ""
        date_el = card.select_one("span.time, time, div.time, div.age")
        date_str = date_el.get_text(strip=True) if date_el else ""
        snippet_el = card.select_one("div.snippet, div.snip, p, "
                                     "div[class*=desc], div[class*=body]")
        snippet = snippet_el.get_text(strip=True) if snippet_el else ""
        if title and href.startswith("http"):
            results.append({
                "title": title, "href": href,
                "source": source, "date": date_str, "snippet": snippet,
            })
        if len(results) >= max_results:
            break

    if not results:
        main = soup.select_one(
            "div.news_core_mainline, main, div#b_results, div[role=main]"
        )
        if main is None:
            main = soup
        for a in main.find_all("a", href=True):
            href = a["href"]
            title = a.get_text(strip=True)
            if not title or not href.startswith("http") or len(title) < 20:
                continue
            parent_classes = " ".join(a.parent.get("class", [])) if a.parent else ""
            if any(x in parent_classes.lower() for x in ["sidebar", "nav", "footer"]):
                continue
            parent_text = a.parent.get_text(strip=True) if a.parent else ""
            snippet = parent_text[len(title):].strip()[:300] if parent_text else ""
            results.append({
                "title": title, "href": href,
                "source": "", "date": "", "snippet": snippet,
            })
            if len(results) >= max_results:
                break

    if not results:
        for a in soup.find_all("a", href=True):
            href = a["href"]
            title = a.get_text(strip=True)
            if title and href.startswith("http") and len(title) > 30:
                results.append({
                    "title": title, "href": href,
                    "source": "", "date": "", "snippet": "",
                })
            if len(results) >= max_results:
                break

    return results


def _generate_relaxed_queries(query):
    words = query.split()
    if len(words) <= 1:
        return [query]
    relaxed = []
    for n in range(len(words) - 1, 0, -1):
        shorter = " ".join(words[:n])
        if shorter not in relaxed:
            relaxed.append(shorter)
    return relaxed


def _bing_news_search_one(query, max_results=10, freshness=None):
    url = f"https://www.bing.com/news/search?q={quote_plus(query)}"
    if freshness:
        codes = {"d": "7", "w": "8", "m": "9"}
        code = codes.get(freshness, "8")
        url += f"&qft=interval%3d%22{code}%22"
    try:
        r = requests.get(url, headers=BROWSER_HEADERS, timeout=20)
        r.raise_for_status()
    except Exception as e:
        print(f"    Bing request failed: {e}")
        return [], None
    soup = BeautifulSoup(r.text, "lxml")
    return _extract_bing_news_links(soup, max_results), soup


def ddg_news_search(query, max_results=10, freshness=None):
    """DDG news — positional query arg for ddgs v7+."""
    for attempt in range(3):
        try:
            kwargs = {
                "region": "wt-wt",
                "safesearch": "off",
                "max_results": max_results,
            }
            if freshness:
                kwargs["timelimit"] = freshness
            res = DDGS().news(query, **kwargs)
            if res:
                print(f"[news] DDG news: {len(res)} results (attempt {attempt+1})")
                return res, query
            print(f"[news] DDG news: 0 results (attempt {attempt+1})")
        except Exception as e:
            print(f"[news] DDG news error: {e} (attempt {attempt+1})")
        time.sleep(2 * (attempt + 1))
    return [], query


def bing_news_with_relaxation(query, max_results=10, freshness=None):
    print(f"[news] Bing News: trying '{query}'...")
    results, soup = _bing_news_search_one(query, max_results, freshness)
    if results:
        print(f"[news] Bing News: {len(results)} results for '{query}'")
        return results, query
    if soup and _has_no_results(soup):
        print(f"    No results for '{query}' — relaxing query...")
    else:
        print(f"    No linkable results for '{query}' — trying broader...")
    for relaxed_q in _generate_relaxed_queries(query):
        print(f"[news] Bing News: trying '{relaxed_q}'...")
        results, soup = _bing_news_search_one(relaxed_q, max_results, freshness)
        if results:
            print(f"[news] Bing News: {len(results)} results for '{relaxed_q}'")
            return results, relaxed_q
        if soup and _has_no_results(soup):
            print(f"    No results for '{relaxed_q}'")
        else:
            print(f"    No linkable results for '{relaxed_q}'")
    return [], query


# ---------------------------------------------------------------------------
# Normalize results from all backends into one format
# ---------------------------------------------------------------------------

def _normalize_results(raw_results):
    """
    DDG web:   {title, href}
    DDG news:  {title, url, body, source, date}   ← different keys!
    Bing news: {title, href, source, date, snippet}
    → all become {title, href, source, date, snippet}
    """
    out = []
    for r in raw_results:
        entry = {
            "title": r.get("title", ""),
            "href":  r.get("href") or r.get("url", ""),
            "source": r.get("source", ""),
            "date": r.get("date", ""),
            "snippet": r.get("snippet") or r.get("body", ""),
            "_effective_query": r.get("_effective_query", ""),
        }
        if entry["href"]:
            out.append(entry)
    return out


# ---------------------------------------------------------------------------
# Unified search dispatcher
# ---------------------------------------------------------------------------

def do_search(query, max_results=10, news_mode=False, freshness=None):
    if news_mode:
        print(f"[search] NEWS mode, freshness={freshness or 'any'}")
        results, effective_q = ddg_news_search(query, max_results, freshness)
        if results:
            normalized = _normalize_results(results)
            for r in normalized:
                r["_effective_query"] = effective_q
            return normalized

        print("[news] DDG returned empty — falling back to Bing News...")
        results, effective_q = bing_news_with_relaxation(
            query, max_results, freshness
        )
        normalized = _normalize_results(results)
        for r in normalized:
            r["_effective_query"] = effective_q
        return normalized
    else:
        raw = ddg_web_search(query, max_results)
        return _normalize_results(raw)


# ---------------------------------------------------------------------------
# Summarizer
# ---------------------------------------------------------------------------

def summarize(text, base_url=LM_STUDIO_URL, max_chars=6000, max_tokens=1024):
    if not text or len(text.split()) < 30:
        return "(Article too short to summarize.)"

    body = text[:max_chars]
    client = OpenAI(base_url=base_url, api_key="lm-studio")

    try:
        models = client.models.list().data
    except Exception as e:
        return f"(Cannot reach LM Studio: {e})"
    if not models:
        return "(LM Studio reachable but no model loaded.)"

    model_id = models[0].id

    prompt = (
        "You are a news summarizer. Read the article below and write a "
        "concise factual summary in 3-5 sentences. Do not add opinions, "
        "do not invent facts, do not use bullet points. Just plain prose.\n\n"
        f"ARTICLE:\n{body}\n\nSUMMARY:"
    )

    resp = client.chat.completions.create(
        model=model_id, temperature=0.2, max_tokens=max_tokens,
        messages=[{"role": "user", "content": prompt}],
    )
    s = (resp.choices[0].message.content or "").strip()
    s = re.sub(r"^SUMMARY:\s*", "", s, flags=re.IGNORECASE)
    if s:
        return s

    print("    [summarizer] Empty — retrying with pre-fill...")
    resp = client.chat.completions.create(
        model=model_id, temperature=0.2, max_tokens=max_tokens,
        messages=[
            {"role": "user", "content": prompt},
            {"role": "assistant", "content": "SUMMARY:"},
        ],
    )
    s = (resp.choices[0].message.content or "").strip()
    s = re.sub(r"^SUMMARY:\s*", "", s, flags=re.IGNORECASE)
    return s or "(Model returned empty even after retry.)"


# ---------------------------------------------------------------------------
# Agent loop
# ---------------------------------------------------------------------------

def agent_search(query, max_results=10, base_url=LM_STUDIO_URL,
                 force_learn=False, news_mode=False, freshness=None,
                 sleep=0.5):
    store = PatternStore()

    print(f"\n{'='*80}")
    print(f"  AGENT SEARCH: {query!r}")
    extra = f" | mode=NEWS freshness={freshness}" if news_mode else ""
    print(f"  {datetime.now():%Y-%m-%d %H:%M:%S}  |  max={max_results}{extra}")
    print('='*80)

    results = do_search(query, max_results, news_mode, freshness)
    if not results:
        print("\n[!] All search backends exhausted.")
        return []

    eff_q = results[0].get("_effective_query", query)
    if eff_q != query:
        print(f"\n  ⚠  Exact query returned nothing — using '{eff_q}' instead.\n")

    print(f"\n[search] {len(results)} results:\n")
    for i, r in enumerate(results, 1):
        meta = ""
        if r.get("date"):
            meta += f"  [{r['date']}]"
        if r.get("source"):
            meta += f"  ({r['source']})"
        print(f"  [{i}] {r['title']}{meta}")
        print(f"      {r['href']}")
        if r.get("snippet"):
            print(f"      ↳ {r['snippet'][:150]}...")

    extracted = []
    for i, r in enumerate(results, 1):
        url = r["href"]
        title = r["title"]
        snippet = r.get("snippet", "")
        source_name = r.get("source", "")

        print(f"\n{'-'*80}\n[{i}/{len(results)}] {title}\n      {url}\n{'-'*80}")

        body = None
        extraction_source = "none"
        result = None

        try:
            result = run(url, base_url=base_url, store=store,
                         force_learn=force_learn)
        except Exception as e:
            print(f"    [!] Extraction error: {e}")

        if result and result.get("body"):
            body = result["body"]
            extraction_source = result.get("source", "extracted")
            print(f"    [extracted] {len(body.split())} words via "
                  f"{extraction_source} (sel: {result.get('selector','?')})")
        elif snippet and len(snippet.split()) >= 15:
            body = snippet
            extraction_source = "snippet-fallback"
            print(f"    [fallback] Using search snippet "
                  f"({len(body.split())} words) — page was JS-gated.")
        else:
            print("    [skip] No extractable body and no usable snippet.")
            continue

        print("    [summarizing]...")
        try:
            summary = summarize(body, base_url=base_url)
        except Exception as e:
            summary = f"(Summarizer failed: {e})"

        entry = {
            "url": url,
            "title": title,
            "search_query_used": eff_q,
            "date": r.get("date", ""),
            "source_name": source_name,
            "selector": result.get("selector") if result else None,
            "extraction_source": extraction_source,
            "word_count": len(body.split()),
            "summary": summary,
            "body": body,
        }
        extracted.append(entry)

        indented = summary.replace("\n", "\n      ")
        print(f"\n    SUMMARY:\n      {indented}")
        time.sleep(sleep)

    print(f"\n{'='*80}")
    print(f"  DONE — {len(extracted)}/{len(results)} pages extracted.")
    if eff_q != query:
        print(f"  (Effective search query: '{eff_q}')")
    print('='*80 + "\n")

    for i, e in enumerate(extracted, 1):
        meta = f" [{e['date']}]" if e.get("date") else ""
        tag = " [SNIPPET]" if e["extraction_source"] == "snippet-fallback" else ""
        print(f"[{i}]{tag} {e['title']}{meta}")
        print(f"    {e['url']}")
        print(f"    {e['summary']}\n")

    return extracted


# ---------------------------------------------------------------------------
# CLI
# ---------------------------------------------------------------------------

def main():
    ap = argparse.ArgumentParser(
        description="Agentic search + extract + summarize (DDG + Bing + LM Studio)."
    )
    ap.add_argument("query", help="Search query")
    ap.add_argument("--max-results", type=int, default=10)
    ap.add_argument("--force", action="store_true",
                    help="ignore cached crawler patterns, re-learn")
    ap.add_argument("--base-url", default=LM_STUDIO_URL)
    ap.add_argument("--json", metavar="FILE")
    ap.add_argument("--news", action="store_true",
                    help="Use NEWS search instead of web")
    ap.add_argument("--freshness", choices=["d", "w", "m"], default=None,
                    help="News recency: d=day, w=week, m=month")
    args = ap.parse_args()

    extracted = agent_search(
        query=args.query,
        max_results=args.max_results,
        base_url=args.base_url,
        force_learn=args.force,
        news_mode=args.news,
        freshness=args.freshness,
    )

    if args.json:
        with open(args.json, "w", encoding="utf-8") as f:
            json.dump(extracted, f, ensure_ascii=False, indent=2)
        print(f"[+] Wrote {len(extracted)} entries to {args.json}")


if __name__ == "__main__":
    main()

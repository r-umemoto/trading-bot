import datetime
import json
import os
import statistics
import tweepy
import functions_framework
from google.events.cloud import firestore as firestoredata

# X (Twitter) APIの認証
def get_x_client():
    consumer_key = os.environ.get("X_CONSUMER_KEY")
    consumer_secret = os.environ.get("X_CONSUMER_SECRET")
    access_token = os.environ.get("X_ACCESS_TOKEN")
    access_token_secret = os.environ.get("X_ACCESS_TOKEN_SECRET")

    # Tweepy v2 Client (無料アカウントでの投稿にはv2が必須です)
    return tweepy.Client(
        consumer_key=consumer_key,
        consumer_secret=consumer_secret,
        access_token=access_token,
        access_token_secret=access_token_secret
    )

@functions_framework.cloud_event
def post_to_x(cloudevent):
    """GCP第2世代のEventarcトリガーで実行されるCloud Function
    """
    print(f"Event ID: {cloudevent['id']}")
    print(f"Event Type: {cloudevent['type']}")
    
    try:
        # google-events ライブラリを使って、APIアクセスなしで高速にバイナリ(Protobuf)を解読！
        print(f"CloudEvent data type: {type(cloudevent.data)}")
        event_data = firestoredata.DocumentEventData.deserialize(cloudevent.data)
        
        # to_dict でプレーン辞書化を試みる
        event_dict = None
        try:
            if hasattr(event_data, "to_dict"):
                event_dict = event_data.to_dict()
                print("Converted event_data to dict using instance.to_dict()")
            elif hasattr(firestoredata.DocumentEventData, "to_dict"):
                event_dict = firestoredata.DocumentEventData.to_dict(event_data)
                print("Converted event_data to dict using class.to_dict()")
        except Exception as e:
            print(f"Warning: Failed to convert event_data to dict: {e}")

        # 辞書化できた場合は辞書から抽出、できない場合は元のオブジェクトから抽出
        # ※ ドキュメント削除イベント（value がなく old_value のみ存在）および
        #   既存ドキュメント更新イベント（value と old_value の両方が存在）は二重ツイート防止のためスキップする
        daily_report = None
        is_update_event = False
        if event_dict:
            print(f"event_dict keys: {list(event_dict.keys())}")
            has_value = bool(event_dict.get("value") and event_dict["value"].get("fields"))
            has_old = bool(event_dict.get("old_value") and event_dict["old_value"].get("fields"))
            if has_value:
                daily_report = event_dict["value"]["fields"]
                is_update_event = has_old
                print("Found fields in event_dict['value']")
            elif event_dict.get("old_value"):
                print("Document was deleted (only old_value present). Skipping tweet.")
                return "Deleted document skipped", 200
            else:
                print("No fields found in event_dict.")
        
        if not daily_report:
            # 従来通りのオブジェクトによるアクセス
            has_value = bool(hasattr(event_data, "value") and event_data.value and event_data.value.fields)
            has_old = bool(hasattr(event_data, "old_value") and event_data.old_value and event_data.old_value.fields)
            if has_value:
                daily_report = event_data.value.fields
                is_update_event = has_old
                print("Found fields in event_data.value")
            elif has_old:
                print("Document was deleted (only old_value present). Skipping tweet.")
                return "Deleted document skipped", 200
            else:
                print("No fields found in the document value.")
                return "No fields", 400
    except Exception as e:
        print(f"Failed to deserialize Firestore Eventarc data: {e}")
        return f"Deserialize Error: {e}", 400

    # _pb 属性があるかチェックして生の Protobuf オブジェクトを取得するヘルパー
    def get_pb(obj):
        if hasattr(obj, "_pb"):
            return obj._pb
        return obj

    # Protobufオブジェクトや辞書から値を取り出すための型解決ヘルパー
    def parse_value(value_obj):
        # 1. プレーンな辞書の場合（to_dict が成功した場合など）
        if isinstance(value_obj, dict):
            if 'string_value' in value_obj:
                return value_obj['string_value']
            if 'double_value' in value_obj:
                return value_obj['double_value']
            if 'integer_value' in value_obj:
                return value_obj['integer_value']
            if 'boolean_value' in value_obj:
                return value_obj['boolean_value']
            if 'array_value' in value_obj:
                arr = value_obj['array_value']
                if arr and 'values' in arr:
                    return [parse_value(v) for v in arr['values']]
            if 'map_value' in value_obj:
                m = value_obj['map_value']
                if m and 'fields' in m:
                    return parse_map(m['fields'])
            if 'null_value' in value_obj:
                return None
            if 'timestamp_value' in value_obj:
                return str(value_obj['timestamp_value'])
            return None

        # 2. 生の Protobuf オブジェクトを用いた ListFields() によるパース
        try:
            pb = get_pb(value_obj)
            fields = pb.ListFields()
            if fields:
                for descriptor, val in fields:
                    field_name = descriptor.name
                    if field_name in ('string_value', 'double_value', 'integer_value', 'boolean_value'):
                        return val
                    elif field_name == 'array_value':
                        if val and hasattr(val, 'values'):
                            return [parse_value(v) for v in val.values]
                    elif field_name == 'map_value':
                        if val and hasattr(val, 'fields'):
                            return parse_map(val.fields)
                        return {}
                    elif field_name == 'null_value':
                        return None
                    elif field_name == 'timestamp_value':
                        return str(val)
                    else:
                        return str(val)
        except Exception as e:
            print(f"Warning inside PB ListFields parsing: {e}")

        # 3. 生の Protobuf オブジェクトを用いた which_oneof() によるパース
        try:
            pb = get_pb(value_obj)
            if hasattr(pb, 'which_oneof'):
                val_type = pb.which_oneof('value_type')
                if val_type:
                    val = getattr(pb, val_type)
                    if val_type in ('string_value', 'double_value', 'integer_value', 'boolean_value'):
                        return val
                    elif val_type == 'array_value':
                        if val and hasattr(val, 'values'):
                            return [parse_value(v) for v in val.values]
                    elif val_type == 'map_value':
                        if val and hasattr(val, 'fields'):
                            return parse_map(val.fields)
                        return {}
                    elif val_type == 'null_value':
                        return None
                    elif val_type == 'timestamp_value':
                        return str(val)
                    else:
                        return str(val)
        except Exception as e:
            print(f"Warning inside PB which_oneof parsing: {e}")

        # 4. 万が一上記すべてで取得できない場合の最終フォールバック
        # Protobuf の oneof 未設定フィールドは 0.0 / 0 / False を返すため、非ゼロ値のみを採用して誤変換を防ぐ
        try:
            if hasattr(value_obj, 'string_value') and value_obj.string_value:
                return value_obj.string_value
            if hasattr(value_obj, 'array_value') and getattr(value_obj.array_value, 'values', None):
                return [parse_value(v) for v in value_obj.array_value.values]
            if hasattr(value_obj, 'map_value') and getattr(value_obj.map_value, 'fields', None):
                return parse_map(value_obj.map_value.fields)
            if hasattr(value_obj, 'double_value') and value_obj.double_value:
                return value_obj.double_value
            if hasattr(value_obj, 'integer_value') and value_obj.integer_value:
                return value_obj.integer_value
            if hasattr(value_obj, 'boolean_value') and value_obj.boolean_value:
                return value_obj.boolean_value
        except Exception as e:
            print(f"Warning inside final fallback: {e}")
        return None

    def parse_map(fields_obj):
        if isinstance(fields_obj, dict):
            return {k: parse_value(v) for k, v in fields_obj.items()}
        try:
            return {k: parse_value(v) for k, v in fields_obj.items()}
        except Exception:
            return {}

    try:
        # データを解析
        report_data = parse_map(daily_report)
        print(f"Successfully deserialized report data: {report_data}")
    except Exception as e:
        print(f"Failed to parse fields: {e}")
        raise

    # 既存ドキュメントの上書き更新時は二重ツイートを防止する（新規作成イベントのみ投稿）
    if is_update_event and not report_data.get("force_tweet"):
        print("Document update event (old_value present). Skipping duplicate tweet.")
        return "Updated document skipped", 200

    # Xへの投稿テキストの生成
    try:
        if report_data.get("report_type") == "weekly":
            # weekly_health_report HTTP Function が直接投稿管理しているドキュメントは二重投稿を防止
            if report_data.get("post_status") in ("posting", "posted"):
                print(f"Weekly report already managed by HTTP function (post_status={report_data.get('post_status')}). Skipping Eventarc tweet.")
                return "Weekly report managed by HTTP function skipped", 200
            tweet_text = generate_weekly_tweet(report_data)
            if not tweet_text:
                print("Weekly report has empty tweet_text. Skipping tweet.")
                return "Empty weekly tweet skipped", 200
        else:
            tweet_text = generate_tweet(report_data)
        # Cloud Loggingで改行ごとに分割されないよう、改行をエスケープして1行で出力します
        # (Python 3.11以下のf-string制約を避けるため、外側で置換を行ってから出力します)
        compact_tweet = tweet_text.replace(chr(10), '\\n')
        print(f"Generated tweet (compact): {compact_tweet}")

        # Xに投稿
        client = get_x_client()
        response = client.create_tweet(text=tweet_text)
        print(f"Successfully tweeted! Tweet ID: {response.data['id']}")
    except Exception as e:
        # @functions_framework.cloud_event はタプル (msg, 500) を返しても HTTP 200 OK になるため、
        # 例外を再送出して Eventarc リトライおよびエラー検知を正しく機能させる。
        print(f"Error during tweeting: {e}")
        raise

    return "Successfully tweeted", 200

def _to_float(val, default=0.0):
    if val is None:
        return default
    try:
        return float(val)
    except (TypeError, ValueError):
        return default


def _to_int(val, default=0):
    if val is None:
        return default
    try:
        return int(val)
    except (TypeError, ValueError):
        return default


def _format_signed(val, decimals=2):
    rounded = round(val, decimals)
    if rounded == 0:
        return f"{0.0:.{decimals}f}"
    sign = "+" if rounded > 0 else ""
    return f"{sign}{rounded:.{decimals}f}"


def _x_weighted_length(text):
    """X (Twitter) の文字数ウェイトを計算する（ASCII=1, 非ASCII=2, 上限280）。"""
    return sum(1 if ord(ch) < 128 else 2 for ch in text)


def _truncate_to_x_limit(text, max_weight=270):
    if _x_weighted_length(text) <= max_weight:
        return text
    out = []
    weight = 0
    ellipsis = "..."
    limit = max_weight - len(ellipsis)
    for ch in text:
        w = 1 if ord(ch) < 128 else 2
        if weight + w > limit:
            break
        out.append(ch)
        weight += w
    return "".join(out) + ellipsis


def _format_ratio(val):
    if val >= 99.9:
        return "∞"
    return f"{val:.2f}"


def generate_tweet(daily_report):
    total = daily_report.get("total", {})
    if not isinstance(total, dict):
        total = {}

    total_pnl = _to_float(total.get("total_pnl", 0.0))
    trades = _to_int(total.get("trades", 0))
    wins = _to_int(total.get("wins", 0))
    losses = _to_int(total.get("losses", 0))
    draws = _to_int(total.get("draws", 0))

    sign = "+" if total_pnl >= 0 else ""
    if trades > 0:
        record = f"{trades}戦 {wins}勝{losses}敗"
        if draws > 0:
            record += f"{draws}分"
        header = f"💰本日損益: {sign}{total_pnl:,.0f}円 ({record})"
    else:
        header = f"💰本日損益: {sign}{total_pnl:,.0f}円 (取引なし)"

    lines = [header]

    execution = daily_report.get("execution")
    if isinstance(execution, dict) and (_to_int(execution.get("fills", 0)) > 0 or _to_int(execution.get("completed_trades", 0)) > 0):
        pf = _to_float(execution.get("profit_factor", 0.0))
        rr = _to_float(execution.get("payoff_ratio", 0.0))
        edge_bps = _to_float(execution.get("edge_bps", 0.0))

        slip_med = _to_float(execution.get("slippage_median_bps", 0.0))
        slip_avg = _to_float(execution.get("slippage_avg_bps", 0.0))
        lat_med = _to_float(execution.get("latency_median_ms", 0.0))
        lat_avg = _to_float(execution.get("latency_avg_ms", 0.0))

        lines.append("")
        lines.append("📈エッジ")
        lines.append(
            f"PF {_format_ratio(pf)} / RR {_format_ratio(rr)} / 期待値 {_format_signed(edge_bps, 1)}bps"
        )
        lines.append("")
        lines.append("⚡執行品質")
        lines.append(
            f"スリッページ: 中央値 {_format_signed(slip_med, 2)} / 平均 {_format_signed(slip_avg, 2)}bps"
        )
        lines.append(f"レイテンシ: 中央値 {lat_med:.0f} / 平均 {lat_avg:.0f}ms")

    lines.append("")
    lines.append("#シストレ #自動売買")

    tweet = "\n".join(lines)

    # X (Twitter) の280ウェイト制限を確実にクリアするためのセーフティ（余裕をもって270）
    if _x_weighted_length(tweet) > 270:
        tweet_no_hash = tweet.split("#")[0].strip()
        if _x_weighted_length(tweet_no_hash) <= 270:
            tweet = tweet_no_hash
        else:
            tweet = _truncate_to_x_limit(tweet_no_hash, 270)

    return tweet


def generate_weekly_tweet(weekly_report):
    """週次健全性レポートの tweet_text を検証し、280ウェイト制限内に収めて返す。"""
    raw = weekly_report.get("tweet_text")
    if not isinstance(raw, str):
        return ""
    text = raw.strip()
    if not text:
        return ""
    if _x_weighted_length(text) > 275:
        text = _truncate_to_x_limit(text, 275)
    return text


_JST = datetime.timezone(datetime.timedelta(hours=9))


def resolve_target_week(ref_date):
    """基準日 (date) から対象週の (week_id, week_start_date, week_end_date) を返す。
    その週の月曜〜金曜（土日の場合は直前の月〜金）を対象とする。
    """
    monday = ref_date - datetime.timedelta(days=ref_date.weekday())
    friday = monday + datetime.timedelta(days=4)
    iso_year, iso_week, _ = monday.isocalendar()
    week_id = f"{iso_year}-W{iso_week:02d}"
    return week_id, monday, friday


def aggregate_weekly_health(week_reports, rolling_reports, week_id, week_start, week_end):
    """Firestore の日次レポート辞書リストから
    「戦略エッジ健全性」「銘柄選定健全性」「執行品質」を診断し、週次ツイート文を生成する。
    """
    def _calc_window(reps):
        trades = wins = losses = draws = 0
        total_pnl = 0.0
        slip_meds = []
        lat_meds = []
        edge_wsum = 0.0
        edge_wtot = 0
        sym_counts = []
        active_sym_total = 0
        fired_sym_total = 0
        for rep in reps:
            total = rep.get("total") or {}
            total_pnl += _to_float(total.get("total_pnl", 0.0))
            trades += _to_int(total.get("trades", 0))
            wins += _to_int(total.get("wins", 0))
            losses += _to_int(total.get("losses", 0))
            draws += _to_int(total.get("draws", 0))

            syms = rep.get("symbols")
            if isinstance(syms, list) and len(syms) > 0:
                sym_counts.append(len(syms))
                active_sym_total += len(syms)
                fired_sym_total += sum(
                    1 for s in syms if isinstance(s, dict) and _to_int(s.get("trades", 0)) > 0
                )

            ex = rep.get("execution")
            if isinstance(ex, dict) and (_to_int(ex.get("fills", 0)) > 0 or _to_int(ex.get("completed_trades", 0)) > 0):
                slip_meds.append(_to_float(ex.get("slippage_median_bps", 0.0)))
                lat_meds.append(_to_float(ex.get("latency_median_ms", 0.0)))
                ct = _to_int(ex.get("completed_trades", 0))
                if ct > 0:
                    edge_wsum += _to_float(ex.get("edge_bps", 0.0)) * ct
                    edge_wtot += ct

        wr = (wins / trades * 100.0) if trades > 0 else 0.0
        avg_pnl = (total_pnl / trades) if trades > 0 else 0.0
        med_slip = statistics.median(slip_meds) if slip_meds else None
        med_lat = statistics.median(lat_meds) if lat_meds else None
        edge_bps = (edge_wsum / edge_wtot) if edge_wtot > 0 else None
        avg_syms = (sum(sym_counts) / len(sym_counts)) if sym_counts else None
        min_syms = min(sym_counts) if sym_counts else None
        fire_rate = (fired_sym_total / active_sym_total * 100.0) if active_sym_total > 0 else None
        return {
            "days": len(reps),
            "trades": trades,
            "wins": wins,
            "losses": losses,
            "draws": draws,
            "win_rate": wr,
            "total_pnl": total_pnl,
            "avg_pnl": avg_pnl,
            "edge_bps": edge_bps,
            "edge_samples": edge_wtot,
            "median_slippage_bps": med_slip,
            "median_latency_ms": med_lat,
            "avg_symbols": avg_syms,
            "min_symbols": min_syms,
            "fire_rate_pct": fire_rate,
        }

    wk = _calc_window(week_reports)
    rl = _calc_window(rolling_reports)

    warnings = []
    # 1. 戦略エッジ劣化チェック（直近ローリングで十分なサンプルがあるのに負の期待値）
    if rl["edge_samples"] >= 15 and rl["edge_bps"] is not None and rl["edge_bps"] < 0:
        warnings.append("エッジ低下")
    elif rl["trades"] >= 20 and rl["total_pnl"] < 0:
        warnings.append("長期期待値負")
    # 2. 銘柄選定の厚み・発火率チェック
    if wk["min_symbols"] is not None and wk["min_symbols"] < 8:
        warnings.append(f"銘柄不足({wk['min_symbols']})")
    if wk["fire_rate_pct"] is not None and wk["fire_rate_pct"] < 15.0 and wk["days"] >= 3:
        warnings.append(f"発火低迷({wk['fire_rate_pct']:.0f}%)")
    # 3. 執行品質チェック
    if wk["median_slippage_bps"] is not None and wk["median_slippage_bps"] > 5.0:
        warnings.append("スリップ悪化")
    if wk["median_latency_ms"] is not None and wk["median_latency_ms"] > 400.0:
        warnings.append("遅延悪化")

    if warnings:
        status = "WARNING"
        verdict = "⚠️" + " / ".join(warnings)
    else:
        status = "HEALTHY"
        verdict = "エッジ・選定・執行とも健全✅"

    period_short = f"{week_start.month}/{week_start.day}〜{week_end.month}/{week_end.day}"

    lines = [f"🩺週次BOT健全性 ({period_short})"]

    # 戦略エッジ（長期ローリング vs 今週）
    rl_edge_str = f"{_format_signed(rl['edge_bps'], 1)}bps" if rl["edge_bps"] is not None else f"{rl['avg_pnl']:+,.0f}円/戦"
    lines.append(f"📈エッジ(直近{rl['days']}日): {rl_edge_str} / 勝率{rl['win_rate']:.1f}% ({rl['trades']}戦)")
    if wk["edge_bps"] is not None:
        lines.append(f"└ 今週: {_format_signed(wk['edge_bps'], 1)}bps / 勝率{wk['win_rate']:.1f}% ({wk['trades']}戦)")
    else:
        lines.append(f"└ 今週: {wk['avg_pnl']:+,.0f}円/戦 / 勝率{wk['win_rate']:.1f}% ({wk['trades']}戦)")

    # 銘柄選定
    if wk["avg_symbols"] is not None:
        fire_str = f" / 発火{wk['fire_rate_pct']:.0f}%" if wk["fire_rate_pct"] is not None else ""
        lines.append(f"🎯選定: 平均{wk['avg_symbols']:.1f}銘柄(最小{wk['min_symbols']}){fire_str}")

    # 執行品質
    if wk["median_slippage_bps"] is not None and wk["median_latency_ms"] is not None:
        lines.append(f"⚡執行: スリップ{_format_signed(wk['median_slippage_bps'], 2)}bps / 遅延{wk['median_latency_ms']:.0f}ms")

    lines.append(f"判定: {verdict}")
    lines.append("")
    lines.append("#シストレ #自動売買")

    tweet = "\n".join(lines)
    if _x_weighted_length(tweet) > 270:
        tweet_no_hash = tweet.split("#")[0].strip()
        if _x_weighted_length(tweet_no_hash) <= 270:
            tweet = tweet_no_hash
        else:
            tweet = _truncate_to_x_limit(tweet_no_hash, 270)

    summary = {
        "week_id": week_id,
        "period": f"{week_start.isoformat()}..{week_end.isoformat()}",
        "week": wk,
        "rolling": rl,
        "status": status,
        "verdict": verdict,
    }
    return summary, tweet


@functions_framework.http
def weekly_health_report(request):
    """Cloud Scheduler から毎週土曜 09:00 JST に呼ばれる HTTP Cloud Function。
    Firestore の daily_reports（直近20営業日＋今週）を集計して、
    戦略エッジ・銘柄選定・執行品質の健全性ツイートを X に投稿し、
    重複防止のため weekly_reports/{week_id} に記録する。
    """
    from google.cloud import firestore as gcfirestore

    args = request.args if request and hasattr(request, "args") else {}
    dry_run = str(args.get("dry_run", "")).lower() in ("1", "true", "yes")
    date_param = args.get("date")
    if date_param:
        try:
            ref_date = datetime.date.fromisoformat(date_param)
        except ValueError:
            return (json.dumps({"error": f"invalid date: {date_param}"}), 400, {"Content-Type": "application/json"})
    else:
        ref_date = datetime.datetime.now(_JST).date()

    week_id, week_start, week_end = resolve_target_week(ref_date)
    # 直近20営業日分を確実にカバーするため45日前から取得
    query_start = week_end - datetime.timedelta(days=45)

    db = gcfirestore.Client()

    # 重複投稿の事前チェック（dry_run 以外。最終的な排他は create() で原子的に保証する）
    # もし前回の Cloud Function がタイムアウト・OOM等で "posting" のまま 10分以上放置された場合は
    # 古いロックを削除して再実行可能にする（永久スタック防止）。
    weekly_doc_ref = db.collection("weekly_reports").document(week_id)
    if not dry_run:
        existing_snap = weekly_doc_ref.get()
        if existing_snap.exists:
            existing_data = existing_snap.to_dict() or {}
            is_stale_posting = False
            if existing_data.get("post_status") == "posting":
                created_raw = existing_data.get("created_at")
                if isinstance(created_raw, str) and created_raw:
                    try:
                        created_dt = datetime.datetime.fromisoformat(created_raw)
                        if created_dt.tzinfo is None:
                            created_dt = created_dt.replace(tzinfo=_JST)
                        if datetime.datetime.now(_JST) - created_dt > datetime.timedelta(minutes=10):
                            is_stale_posting = True
                    except ValueError:
                        pass
            if is_stale_posting:
                print(f"Reclaiming stale 'posting' lock for {week_id}")
                weekly_doc_ref.delete()
            else:
                msg = {"status": "skipped", "reason": "already_posted", "week_id": week_id}
                print(f"Weekly report already posted: {week_id}")
                return (json.dumps(msg, ensure_ascii=False), 200, {"Content-Type": "application/json"})

    # ドキュメントID (YYYY-MM-DD) で範囲クエリすることで date フィールド欠落ドキュメントの取りこぼしを防ぐ
    daily_col = db.collection("daily_reports")
    docs = (
        daily_col
        .where("__name__", ">=", daily_col.document(query_start.isoformat()))
        .where("__name__", "<=", daily_col.document(week_end.isoformat()))
        .stream()
    )

    all_reports = []
    for doc in docs:
        data = doc.to_dict() or {}
        d_str = data.get("date") or doc.id
        data["date"] = d_str
        all_reports.append(data)

    all_reports.sort(key=lambda r: r.get("date", ""))
    rolling_reports = all_reports[-20:]
    week_reports = [
        r for r in all_reports
        if week_start.isoformat() <= r.get("date", "") <= week_end.isoformat()
    ]

    if not week_reports:
        msg = {
            "status": "skipped",
            "reason": "no_trading_days",
            "week_id": week_id,
            "period": f"{week_start.isoformat()}..{week_end.isoformat()}",
        }
        print(f"No daily reports found for {week_id}. Skipping tweet.")
        return (json.dumps(msg, ensure_ascii=False), 200, {"Content-Type": "application/json"})

    summary, tweet_text = aggregate_weekly_health(
        week_reports, rolling_reports, week_id, week_start, week_end
    )

    result = {
        "dry_run": dry_run,
        "week_id": week_id,
        "weighted_length": _x_weighted_length(tweet_text),
        "tweet_text": tweet_text,
        "summary": summary,
    }

    if dry_run:
        print(f"[DRY-RUN] Weekly tweet ({week_id}): {tweet_text.replace(chr(10), ' | ')}")
        return (json.dumps(result, ensure_ascii=False), 200, {"Content-Type": "application/json"})

    # ツイート前に原子的にロックドキュメントを作成（並列実行・リトライ時の二重投稿を防止）
    try:
        weekly_doc_ref.create({
            "week_id": week_id,
            "report_type": "weekly",
            "post_status": "posting",
            "tweet_text": tweet_text,
            "summary": summary,
            "created_at": datetime.datetime.now(_JST).isoformat(),
        })
    except Exception as e:
        if type(e).__name__ == "AlreadyExists" or "AlreadyExists" in str(e):
            msg = {"status": "skipped", "reason": "already_posted", "week_id": week_id}
            print(f"Weekly report lock already exists: {week_id}")
            return (json.dumps(msg, ensure_ascii=False), 200, {"Content-Type": "application/json"})
        print(f"Error creating weekly report lock ({week_id}): {e}")
        return (json.dumps({"error": str(e)}), 500, {"Content-Type": "application/json"})

    try:
        client = get_x_client()
        response = client.create_tweet(text=tweet_text)
        tweet_id = response.data["id"]
        print(f"Successfully tweeted weekly report ({week_id})! Tweet ID: {tweet_id}")
    except Exception as e:
        print(f"Error during weekly tweeting: {e}")
        try:
            weekly_doc_ref.delete()
        except Exception as del_err:
            print(f"Warning: failed to release weekly report lock ({week_id}): {del_err}")
        return (json.dumps({"error": str(e)}), 500, {"Content-Type": "application/json"})

    try:
        weekly_doc_ref.update({
            "post_status": "posted",
            "tweet_id": str(tweet_id),
            "posted_at": datetime.datetime.now(_JST).isoformat(),
        })
    except Exception as e:
        # ツイート自体は成功しロックも残っているため、リトライによる二重投稿を避けるため 200 で警告ログに留める
        print(f"Warning: tweeted ({tweet_id}) but failed to update Firestore status for {week_id}: {e}")

    result["tweet_id"] = str(tweet_id)
    return (json.dumps(result, ensure_ascii=False), 200, {"Content-Type": "application/json"})



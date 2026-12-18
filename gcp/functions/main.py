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
        # ※ ドキュメント削除イベント（value がなく old_value のみ存在）の場合は誤爆ツイートを防ぐためスキップする
        daily_report = None
        if event_dict:
            print(f"event_dict keys: {list(event_dict.keys())}")
            if "value" in event_dict and event_dict["value"] and "fields" in event_dict["value"]:
                daily_report = event_dict["value"]["fields"]
                print("Found fields in event_dict['value']")
            elif "old_value" in event_dict and event_dict["old_value"]:
                print("Document was deleted (only old_value present). Skipping tweet.")
                return "Deleted document skipped", 200
            else:
                print("No fields found in event_dict.")
        
        if not daily_report:
            # 従来通りのオブジェクトによるアクセス
            if hasattr(event_data, "value") and event_data.value and event_data.value.fields:
                daily_report = event_data.value.fields
                print("Found fields in event_data.value")
            elif hasattr(event_data, "old_value") and event_data.old_value and event_data.old_value.fields:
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
        try:
            if hasattr(value_obj, 'string_value') and value_obj.string_value:
                return value_obj.string_value
            if hasattr(value_obj, 'double_value') and value_obj.double_value is not None:
                return value_obj.double_value
            if hasattr(value_obj, 'integer_value') and value_obj.integer_value is not None:
                return value_obj.integer_value
            if hasattr(value_obj, 'boolean_value') and value_obj.boolean_value is not None:
                return value_obj.boolean_value
            if hasattr(value_obj, 'array_value') and value_obj.array_value:
                return [parse_value(v) for v in value_obj.array_value.values]
            if hasattr(value_obj, 'map_value') and value_obj.map_value:
                return parse_map(value_obj.map_value.fields)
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
        return f"Parse Error: {e}", 500

    # Xへの投稿テキストの生成
    try:
        if report_data.get("report_type") == "weekly":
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
        print(f"Error during tweeting: {e}")
        return f"Error: {e}", 500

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
    月〜金ならその週の月〜金、土・日なら直前の月〜金を対象とする。
    """
    weekday = ref_date.weekday()  # Mon=0 .. Sun=6
    if weekday >= 5:
        monday = ref_date - datetime.timedelta(days=weekday)
    else:
        monday = ref_date - datetime.timedelta(days=weekday)
    friday = monday + datetime.timedelta(days=4)
    iso_year, iso_week, _ = monday.isocalendar()
    week_id = f"{iso_year}-W{iso_week:02d}"
    return week_id, monday, friday


def aggregate_weekly_health(week_reports, month_reports, week_id, week_start, week_end):
    """Firestore の日次レポート辞書リストから週次健全性サマリーとツイート文を生成する。"""
    weekly_pnl = 0.0
    trades = wins = losses = draws = 0
    slip_meds = []
    lat_meds = []
    edge_weighted_sum = 0.0
    edge_weight_total = 0

    for rep in week_reports:
        total = rep.get("total") or {}
        weekly_pnl += _to_float(total.get("total_pnl", 0.0))
        trades += _to_int(total.get("trades", 0))
        wins += _to_int(total.get("wins", 0))
        losses += _to_int(total.get("losses", 0))
        draws += _to_int(total.get("draws", 0))

        ex = rep.get("execution")
        if isinstance(ex, dict) and (_to_int(ex.get("fills", 0)) > 0 or _to_int(ex.get("completed_trades", 0)) > 0):
            slip_meds.append(_to_float(ex.get("slippage_median_bps", 0.0)))
            lat_meds.append(_to_float(ex.get("latency_median_ms", 0.0)))
            ct = _to_int(ex.get("completed_trades", 0))
            if ct > 0:
                edge_weighted_sum += _to_float(ex.get("edge_bps", 0.0)) * ct
                edge_weight_total += ct

    monthly_pnl = 0.0
    for rep in month_reports:
        total = rep.get("total") or {}
        monthly_pnl += _to_float(total.get("total_pnl", 0.0))

    med_slip = statistics.median(slip_meds) if slip_meds else None
    med_lat = statistics.median(lat_meds) if lat_meds else None
    avg_edge_bps = (edge_weighted_sum / edge_weight_total) if edge_weight_total > 0 else None

    warnings = []
    if med_slip is not None and med_slip > 5.0:
        warnings.append("スリッページ悪化注意")
    if med_lat is not None and med_lat > 400.0:
        warnings.append("レイテンシ遅延注意")
    if trades == 0 and len(week_reports) > 0:
        warnings.append("週間取引0件")

    if warnings:
        status = "WARNING"
        verdict = "⚠️" + " / ".join(warnings)
    else:
        status = "HEALTHY"
        verdict = "執行品質・稼働とも異常なし✅"

    period_short = f"{week_start.month}/{week_start.day}〜{week_end.month}/{week_end.day}"
    w_sign = "+" if weekly_pnl >= 0 else ""
    m_sign = "+" if monthly_pnl >= 0 else ""

    if trades > 0:
        rec = f"{trades}戦 {wins}勝{losses}敗"
        if draws > 0:
            rec += f"{draws}分"
    else:
        rec = "取引なし"

    lines = [
        f"📊週次BOT健全性チェック ({period_short})",
        f"週間損益: {w_sign}{weekly_pnl:,.0f}円 ({rec})",
        f"{week_end.month}月累計: {m_sign}{monthly_pnl:,.0f}円 ({len(month_reports)}営業日)",
    ]
    if avg_edge_bps is not None:
        lines.append(f"📈期待値: {_format_signed(avg_edge_bps, 1)}bps")
    if med_slip is not None and med_lat is not None:
        lines.append(
            f"⚡執行: スリップ {_format_signed(med_slip, 2)}bps / 遅延 {med_lat:.0f}ms"
        )
    lines.append(f"🩺診断: {verdict}")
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
        "trading_days": len(week_reports),
        "weekly_pnl": weekly_pnl,
        "trades": trades,
        "wins": wins,
        "losses": losses,
        "draws": draws,
        "monthly_pnl": monthly_pnl,
        "monthly_days": len(month_reports),
        "median_slippage_bps": med_slip,
        "median_latency_ms": med_lat,
        "avg_edge_bps": avg_edge_bps,
        "status": status,
        "verdict": verdict,
    }
    return summary, tweet


@functions_framework.http
def weekly_health_report(request):
    """Cloud Scheduler から毎週土曜 09:00 JST に呼ばれる HTTP Cloud Function。
    Firestore の daily_reports を集計して週次健全性ツイートを X に投稿し、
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
    month_start = week_end.replace(day=1)
    query_start = min(week_start, month_start)

    db = gcfirestore.Client()

    # 重複投稿チェック（dry_run 以外）
    weekly_doc_ref = db.collection("weekly_reports").document(week_id)
    if not dry_run and weekly_doc_ref.get().exists:
        msg = {"status": "skipped", "reason": "already_posted", "week_id": week_id}
        print(f"Weekly report already posted: {week_id}")
        return (json.dumps(msg, ensure_ascii=False), 200, {"Content-Type": "application/json"})

    # daily_reports から対象期間のドキュメントを取得（ドキュメントIDが YYYY-MM-DD 形式）
    docs = (
        db.collection("daily_reports")
        .where("date", ">=", query_start.isoformat())
        .where("date", "<=", week_end.isoformat())
        .stream()
    )

    week_reports = []
    month_reports = []
    target_month_prefix = week_end.strftime("%Y-%m")
    for doc in docs:
        data = doc.to_dict() or {}
        d_str = data.get("date") or doc.id
        if week_start.isoformat() <= d_str <= week_end.isoformat():
            week_reports.append(data)
        if d_str.startswith(target_month_prefix) and d_str <= week_end.isoformat():
            month_reports.append(data)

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
        week_reports, month_reports, week_id, week_start, week_end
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

    try:
        client = get_x_client()
        response = client.create_tweet(text=tweet_text)
        tweet_id = response.data["id"]
        print(f"Successfully tweeted weekly report ({week_id})! Tweet ID: {tweet_id}")
    except Exception as e:
        print(f"Error during weekly tweeting: {e}")
        return (json.dumps({"error": str(e)}), 500, {"Content-Type": "application/json"})

    weekly_doc_ref.set({
        "week_id": week_id,
        "report_type": "weekly",
        "tweet_id": str(tweet_id),
        "tweet_text": tweet_text,
        "summary": summary,
        "created_at": datetime.datetime.now(_JST).isoformat(),
    })
    result["tweet_id"] = str(tweet_id)
    return (json.dumps(result, ensure_ascii=False), 200, {"Content-Type": "application/json"})



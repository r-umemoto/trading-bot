import sys
import types
import unittest
from pathlib import Path

# テスト環境で外部依存 (tweepy / functions_framework / google.events) が未導入でも
# generate_tweet の単体テストを実行できるように最小スタブを差し込む
if "tweepy" not in sys.modules:
    sys.modules["tweepy"] = types.ModuleType("tweepy")
if "functions_framework" not in sys.modules:
    ff = types.ModuleType("functions_framework")
    ff.cloud_event = lambda fn: fn
    ff.http = lambda fn: fn
    sys.modules["functions_framework"] = ff
if "google.events.cloud" not in sys.modules:
    google_mod = types.ModuleType("google")
    events_mod = types.ModuleType("google.events")
    cloud_mod = types.ModuleType("google.events.cloud")
    cloud_mod.firestore = types.ModuleType("firestore")
    sys.modules.setdefault("google", google_mod)
    sys.modules.setdefault("google.events", events_mod)
    sys.modules["google.events.cloud"] = cloud_mod

sys.path.insert(0, str(Path(__file__).resolve().parent))
import main  # noqa: E402


class TestGenerateTweet(unittest.TestCase):
    def test_full_report_with_execution_metrics(self):
        report = {
            "date": "2026-12-07",
            "total": {
                "trades": 15,
                "wins": 7,
                "losses": 8,
                "draws": 0,
                "total_pnl": 10650.0,
            },
            "strats": [
                {"name": "stage_action_long", "total_pnl": 10650.0},
            ],
            "execution": {
                "fills": 15,
                "completed_trades": 15,
                "slippage_median_bps": 0.0,
                "slippage_avg_bps": 1.68,
                "latency_median_ms": 146.0,
                "latency_avg_ms": 154.0,
                "profit_factor": 2.22,
                "payoff_ratio": 2.54,
                "edge_bps": 14.5,
                "avg_pnl": 710.0,
            },
        }
        tweet = main.generate_tweet(report)
        self.assertLessEqual(main._x_weighted_length(tweet), 270)
        self.assertIn("💰本日損益: +10,650円 (15戦 7勝8敗)", tweet)
        self.assertIn("PF 2.22 / RR 2.54 / 期待値 +14.5bps", tweet)
        self.assertIn("スリッページ: 中央値 0.00 / 平均 +1.68bps", tweet)
        self.assertIn("レイテンシ: 中央値 146 / 平均 154ms", tweet)
        self.assertIn("#シストレ #自動売買", tweet)
        # 戦略別損益が含まれないこと
        self.assertNotIn("stage_action_long", tweet)
        self.assertNotIn("ベスト", tweet)

    def test_negative_pnl_with_draws_and_infinite_ratio(self):
        report = {
            "total": {
                "trades": 21,
                "wins": 9,
                "losses": 11,
                "draws": 1,
                "total_pnl": -3700.0,
            },
            "execution": {
                "fills": 21,
                "completed_trades": 21,
                "slippage_median_bps": 0.0,
                "slippage_avg_bps": -0.71,
                "latency_median_ms": 72.0,
                "latency_avg_ms": 108.0,
                "profit_factor": 99.99,
                "payoff_ratio": 99.99,
                "edge_bps": -3.9,
            },
        }
        tweet = main.generate_tweet(report)
        self.assertLessEqual(main._x_weighted_length(tweet), 270)
        self.assertIn("💰本日損益: -3,700円 (21戦 9勝11敗1分)", tweet)
        self.assertIn("PF ∞ / RR ∞ / 期待値 -3.9bps", tweet)
        self.assertIn("スリッページ: 中央値 0.00 / 平均 -0.71bps", tweet)

    def test_no_trades_fallback(self):
        report = {
            "total": {
                "trades": 0,
                "wins": 0,
                "losses": 0,
                "draws": 0,
                "total_pnl": 0.0,
            },
        }
        tweet = main.generate_tweet(report)
        self.assertLessEqual(main._x_weighted_length(tweet), 270)
        self.assertIn("💰本日損益: +0円 (取引なし)", tweet)
        self.assertNotIn("📈エッジ", tweet)
        self.assertIn("#シストレ #自動売買", tweet)

    def test_missing_execution_fallback(self):
        report = {
            "total": {
                "trades": 5,
                "wins": 3,
                "losses": 2,
                "draws": 0,
                "total_pnl": 4200.0,
            },
            "strats": [{"name": "stage_action_long", "total_pnl": 4200.0}],
        }
        tweet = main.generate_tweet(report)
        self.assertLessEqual(main._x_weighted_length(tweet), 270)
        self.assertIn("💰本日損益: +4,200円 (5戦 3勝2敗)", tweet)
        self.assertNotIn("stage_action_long", tweet)
        self.assertNotIn("📈エッジ", tweet)

    def test_weekly_report_tweet(self):
        report = {
            "report_type": "weekly",
            "week_id": "2026-W51",
            "tweet_text": "📊週次健全性チェック (12/14〜12/18)\n週間損益: +12,350円\n執行品質: スリップ 0.0bps / 遅延 120ms\n異常なし✅\n\n#シストレ #自動売買",
        }
        tweet = main.generate_weekly_tweet(report)
        self.assertLessEqual(main._x_weighted_length(tweet), 275)
        self.assertIn("週次健全性チェック", tweet)
        self.assertIn("#シストレ #自動売買", tweet)

    def test_weekly_report_truncates_over_limit(self):
        report = {
            "report_type": "weekly",
            "week_id": "2026-W51",
            "tweet_text": "あ" * 200,
        }
        tweet = main.generate_weekly_tweet(report)
        self.assertLessEqual(main._x_weighted_length(tweet), 275)
        self.assertTrue(tweet.endswith("..."))

    def test_weekly_report_empty_returns_empty(self):
        self.assertEqual(main.generate_weekly_tweet({"report_type": "weekly", "tweet_text": "   "}), "")

    def test_resolve_target_week_saturday(self):
        import datetime
        week_id, start, end = main.resolve_target_week(datetime.date(2026, 12, 19))
        self.assertEqual(week_id, "2026-W51")
        self.assertEqual(start, datetime.date(2026, 12, 14))
        self.assertEqual(end, datetime.date(2026, 12, 18))

    def test_aggregate_weekly_health_healthy(self):
        import datetime
        syms_ok = [{"name": f"S{i}", "trades": 1 if i < 4 else 0} for i in range(12)]
        week_reps = [
            {
                "date": "2026-12-16",
                "total": {"trades": 8, "wins": 4, "losses": 4, "draws": 0, "total_pnl": 2500.0},
                "symbols": syms_ok,
                "execution": {"fills": 8, "completed_trades": 8, "edge_bps": 12.0, "slippage_median_bps": 0.0, "latency_median_ms": 120.0},
            },
            {
                "date": "2026-12-17",
                "total": {"trades": 7, "wins": 4, "losses": 2, "draws": 1, "total_pnl": 3500.0},
                "symbols": syms_ok,
                "execution": {"fills": 7, "completed_trades": 7, "edge_bps": 18.0, "slippage_median_bps": 0.5, "latency_median_ms": 140.0},
            },
        ]
        rolling_reps = week_reps + [
            {
                "date": "2026-12-10",
                "total": {"trades": 6, "wins": 5, "losses": 1, "draws": 0, "total_pnl": 16000.0},
                "symbols": syms_ok,
                "execution": {"fills": 6, "completed_trades": 6, "edge_bps": 40.0, "slippage_median_bps": 0.0, "latency_median_ms": 110.0},
            },
        ]
        summary, tweet = main.aggregate_weekly_health(
            week_reps, rolling_reps, "2026-W51", datetime.date(2026, 12, 14), datetime.date(2026, 12, 18)
        )
        self.assertEqual(summary["status"], "HEALTHY")
        self.assertLessEqual(main._x_weighted_length(tweet), 270)
        self.assertIn("🩺週次BOT健全性 (12/14〜12/18)", tweet)
        self.assertIn("📈エッジ(直近3日):", tweet)
        self.assertIn("🎯選定: 平均12.0銘柄(最小12) / 発火33%", tweet)
        self.assertIn("エッジ・選定・執行とも健全✅", tweet)
        self.assertIn("#シストレ #自動売買", tweet)

    def test_aggregate_weekly_health_warnings(self):
        import datetime
        syms_low = [{"name": f"S{i}", "trades": 0} for i in range(5)]
        week_reps = [
            {
                "date": "2026-12-17",
                "total": {"trades": 16, "wins": 4, "losses": 12, "draws": 0, "total_pnl": -5000.0},
                "symbols": syms_low,
                "execution": {"fills": 16, "completed_trades": 16, "edge_bps": -12.0, "slippage_median_bps": 8.5, "latency_median_ms": 450.0},
            },
        ]
        summary, tweet = main.aggregate_weekly_health(
            week_reps, week_reps, "2026-W51", datetime.date(2026, 12, 14), datetime.date(2026, 12, 18)
        )
        self.assertEqual(summary["status"], "WARNING")
        self.assertIn("エッジ低下", tweet)
        self.assertIn("銘柄不足(5)", tweet)
        self.assertIn("スリップ悪化", tweet)
        self.assertIn("遅延悪化", tweet)


class _AlreadyExists(Exception):
    pass


class TestWeeklyHealthReportAtomicLock(unittest.TestCase):
    def _make_fake_firestore(self, daily_docs, lock_already_exists=False, update_fails=False):
        state = {"created": [], "updated": [], "deleted": 0, "where_fields": []}

        class FakeSnap:
            def __init__(self, doc_id, data, exists=True):
                self.id = doc_id
                self._data = data
                self.exists = exists

            def to_dict(self):
                return dict(self._data)

        class FakeDocRef:
            def __init__(self, col_name, doc_id):
                self.col_name = col_name
                self.id = doc_id

            def get(self):
                return FakeSnap(self.id, {}, exists=False)

            def create(self, payload):
                if lock_already_exists:
                    raise _AlreadyExists("AlreadyExists")
                state["created"].append(payload)

            def update(self, payload):
                if update_fails:
                    raise RuntimeError("firestore update timeout")
                state["updated"].append(payload)

            def delete(self):
                state["deleted"] += 1

        class FakeCollection:
            def __init__(self, name):
                self.name = name

            def document(self, doc_id):
                return FakeDocRef(self.name, doc_id)

            def where(self, field, op, val):
                state["where_fields"].append(field)
                return self

            def stream(self):
                return [FakeSnap(k, v) for k, v in daily_docs.items()]

        class FakeClient:
            def collection(self, name):
                return FakeCollection(name)

        return FakeClient, state

    def test_creates_lock_before_tweet_and_updates_after(self):
        daily_docs = {
            "2026-12-17": {
                "total": {"trades": 5, "wins": 3, "losses": 2, "draws": 0, "total_pnl": 2000.0},
            }
        }
        FakeClient, state = self._make_fake_firestore(daily_docs)
        fake_gc_fs = types.ModuleType("google.cloud.firestore")
        fake_gc_fs.Client = FakeClient
        fake_gc = types.ModuleType("google.cloud")
        fake_gc.firestore = fake_gc_fs

        calls = []

        class FakeXClient:
            def create_tweet(self, text):
                calls.append(("tweet", len(state["created"])))
                return types.SimpleNamespace(data={"id": "tw-123"})

        orig_get_x = main.get_x_client
        orig_gc = sys.modules.get("google.cloud")
        orig_gc_fs = sys.modules.get("google.cloud.firestore")
        try:
            sys.modules["google.cloud"] = fake_gc
            sys.modules["google.cloud.firestore"] = fake_gc_fs
            main.get_x_client = lambda: FakeXClient()
            req = types.SimpleNamespace(args={"date": "2026-12-19"})
            body, status, _ = main.weekly_health_report(req)
        finally:
            main.get_x_client = orig_get_x
            if orig_gc is None:
                sys.modules.pop("google.cloud", None)
            else:
                sys.modules["google.cloud"] = orig_gc
            if orig_gc_fs is None:
                sys.modules.pop("google.cloud.firestore", None)
            else:
                sys.modules["google.cloud.firestore"] = orig_gc_fs

        self.assertEqual(status, 200)
        # create() が tweet より先に呼ばれていること
        self.assertEqual(calls, [("tweet", 1)])
        self.assertEqual(state["created"][0]["post_status"], "posting")
        self.assertEqual(state["updated"][0]["post_status"], "posted")
        self.assertEqual(state["updated"][0]["tweet_id"], "tw-123")
        # ドキュメントID (__name__) ベースのクエリであること
        self.assertEqual(state["where_fields"], ["__name__", "__name__"])

    def test_already_exists_skips_tweet(self):
        daily_docs = {
            "2026-12-17": {
                "total": {"trades": 5, "wins": 3, "losses": 2, "draws": 0, "total_pnl": 2000.0},
            }
        }
        FakeClient, _ = self._make_fake_firestore(daily_docs, lock_already_exists=True)
        fake_gc_fs = types.ModuleType("google.cloud.firestore")
        fake_gc_fs.Client = FakeClient
        fake_gc = types.ModuleType("google.cloud")
        fake_gc.firestore = fake_gc_fs

        tweeted = []

        class FakeXClient:
            def create_tweet(self, text):
                tweeted.append(text)
                return types.SimpleNamespace(data={"id": "tw-dup"})

        orig_get_x = main.get_x_client
        orig_gc = sys.modules.get("google.cloud")
        orig_gc_fs = sys.modules.get("google.cloud.firestore")
        try:
            sys.modules["google.cloud"] = fake_gc
            sys.modules["google.cloud.firestore"] = fake_gc_fs
            main.get_x_client = lambda: FakeXClient()
            req = types.SimpleNamespace(args={"date": "2026-12-19"})
            body, status, _ = main.weekly_health_report(req)
        finally:
            main.get_x_client = orig_get_x
            if orig_gc is None:
                sys.modules.pop("google.cloud", None)
            else:
                sys.modules["google.cloud"] = orig_gc
            if orig_gc_fs is None:
                sys.modules.pop("google.cloud.firestore", None)
            else:
                sys.modules["google.cloud.firestore"] = orig_gc_fs

        self.assertEqual(status, 200)
        self.assertEqual(tweeted, [])
        self.assertIn("already_posted", body)

    def test_post_to_x_raises_on_tweet_failure_for_eventarc_retry(self):
        class FakeEventData:
            def to_dict(self):
                return {
                    "value": {
                        "fields": {
                            "date": {"string_value": "2026-12-18"},
                            "total": {"map_value": {"fields": {"trades": {"integer_value": 1}, "wins": {"integer_value": 1}, "losses": {"integer_value": 0}, "draws": {"integer_value": 0}, "total_pnl": {"double_value": 1000.0}}}},
                        }
                    }
                }

        class FailingXClient:
            def create_tweet(self, text):
                raise RuntimeError("X API 503 temporary outage")

        orig_get_x = main.get_x_client
        orig_deser = getattr(main.firestoredata, "DocumentEventData", None)
        try:
            main.firestoredata.DocumentEventData = types.SimpleNamespace(deserialize=lambda data: FakeEventData())
            main.get_x_client = lambda: FailingXClient()
            ce = types.SimpleNamespace(data=b"dummy")
            ce_dict = {"id": "ev-1", "type": "google.cloud.firestore.document.v1.written"}

            class FakeCloudEvent(dict):
                def __init__(self, d, data):
                    super().__init__(d)
                    self.data = data

            with self.assertRaises(RuntimeError):
                main.post_to_x(FakeCloudEvent(ce_dict, b"dummy"))
        finally:
            main.get_x_client = orig_get_x
            if orig_deser is not None:
                main.firestoredata.DocumentEventData = orig_deser

    def test_post_to_x_skips_update_event_to_prevent_duplicate_tweet(self):
        class FakeUpdateEventData:
            def to_dict(self):
                fields = {
                    "date": {"string_value": "2026-12-18"},
                    "total": {"map_value": {"fields": {"trades": {"integer_value": 1}, "total_pnl": {"double_value": 1000.0}}}},
                }
                return {"value": {"fields": fields}, "old_value": {"fields": fields}}

        tweeted = []

        class FakeXClient:
            def create_tweet(self, text):
                tweeted.append(text)
                return types.SimpleNamespace(data={"id": "tw-dup"})

        orig_get_x = main.get_x_client
        orig_deser = getattr(main.firestoredata, "DocumentEventData", None)
        try:
            main.firestoredata.DocumentEventData = types.SimpleNamespace(deserialize=lambda data: FakeUpdateEventData())
            main.get_x_client = lambda: FakeXClient()

            class FakeCloudEvent(dict):
                def __init__(self, d, data):
                    super().__init__(d)
                    self.data = data

            msg, status = main.post_to_x(FakeCloudEvent({"id": "ev-2", "type": "written"}, b"dummy"))
            self.assertEqual(status, 200)
            self.assertIn("Updated document skipped", msg)
            self.assertEqual(tweeted, [])
        finally:
            main.get_x_client = orig_get_x
            if orig_deser is not None:
                main.firestoredata.DocumentEventData = orig_deser


if __name__ == "__main__":
    unittest.main()

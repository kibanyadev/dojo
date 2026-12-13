-- +goose Up
-- The exam spend alarm (design 3.14, R87). The flag is the hours of exam machine time in a calendar month at or above
-- which A1 and A3 show an alarm and the API logs one; 0 turns it off. The placeholder waits for M0b to price the exam
-- instance type. dojo_admin reads four columns of ai_reviews, none of them a learner or org id, to total the exam
-- reviewer tokens (item_id starts with "exam:", R80).
INSERT INTO system_flags (key, value) VALUES ('exam_spend_alarm_h', '1000'::jsonb);

GRANT SELECT (item_id, created_at, tokens_in, tokens_out) ON ai_reviews TO dojo_admin;

-- +goose Down
REVOKE SELECT (item_id, created_at, tokens_in, tokens_out) ON ai_reviews FROM dojo_admin;
DELETE FROM system_flags WHERE key = 'exam_spend_alarm_h';

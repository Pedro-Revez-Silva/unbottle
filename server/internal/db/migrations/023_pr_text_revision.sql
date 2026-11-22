ALTER TABLE prs ADD COLUMN text_revision INTEGER NOT NULL DEFAULT 1;

CREATE TRIGGER prs_text_revision AFTER UPDATE OF title, body ON prs
WHEN NEW.title IS NOT OLD.title OR NEW.body IS NOT OLD.body
BEGIN
  UPDATE prs SET text_revision = NEW.text_revision + 1 WHERE id = NEW.id;
END;

-- A database of its own, apart from the shop: views on views, a view with
-- invoker rights, a trigger that calls a procedure, a procedure that calls a
-- function and a procedure, a table with a FULLTEXT index and generated
-- columns, a function whose definer exists nowhere, and forty routines.
-- Loaded into an empty database, by a user that may set any definer, with
-- the client's --comments. Dates are fixed.
CREATE TABLE authors (
  id INT UNSIGNED NOT NULL AUTO_INCREMENT,
  name VARCHAR(100) NOT NULL,
  email VARCHAR(191) NOT NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uq_authors_email (email)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE articles (
  id INT UNSIGNED NOT NULL AUTO_INCREMENT,
  author_id INT UNSIGNED NOT NULL,
  title VARCHAR(200) NOT NULL,
  body TEXT NOT NULL,
  published_at DATETIME NULL,
  word_count INT AS (CHAR_LENGTH(body) - CHAR_LENGTH(REPLACE(body, ' ', '')) + 1) STORED,
  slug VARCHAR(200) AS (LOWER(REPLACE(title, ' ', '-'))) VIRTUAL,
  PRIMARY KEY (id),
  KEY idx_articles_author (author_id),
  FULLTEXT KEY ft_articles (title, body),
  CONSTRAINT fk_articles_author FOREIGN KEY (author_id) REFERENCES authors (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE audit_log (
  id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  article_id INT UNSIGNED NOT NULL,
  action VARCHAR(20) NOT NULL,
  at DATETIME NOT NULL,
  PRIMARY KEY (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

INSERT INTO authors (name, email)
SELECT CONCAT('Author ', seq), CONCAT('author', seq, '@example.com') FROM seq_1_to_12;

INSERT INTO articles (author_id, title, body, published_at)
SELECT 1 + seq % 12,
       CONCAT('Article number ', seq),
       CONCAT('Some words about topic ', seq % 17, ' and the reasons it matters, written ', seq, ' times over'),
       IF(seq % 3 = 0, NULL, '2026-01-01' + INTERVAL seq HOUR)
FROM seq_1_to_300;

INSERT INTO audit_log (article_id, action, at)
SELECT seq, 'create', '2026-01-01' + INTERVAL seq MINUTE FROM seq_1_to_300;

DELIMITER //

CREATE FUNCTION word_bucket(p_words INT) RETURNS VARCHAR(10)
DETERMINISTIC
BEGIN
  -- short, medium or long
  RETURN CASE WHEN p_words < 10 THEN 'short' WHEN p_words < 15 THEN 'medium' ELSE 'long' END;
END//

CREATE PROCEDURE log_action(IN p_article INT UNSIGNED, IN p_action VARCHAR(20))
MODIFIES SQL DATA
BEGIN
  INSERT INTO audit_log (article_id, action, at) VALUES (p_article, p_action, NOW());
END//

-- Calls a function and a procedure.
CREATE PROCEDURE publish_article(IN p_id INT UNSIGNED)
MODIFIES SQL DATA
BEGIN
  UPDATE articles SET published_at = NOW() WHERE id = p_id AND word_bucket(word_count) <> 'short';
  CALL log_action(p_id, 'publish');
END//

-- Its definer is a user that exists on neither server.
CREATE DEFINER = `ghost`@`%` FUNCTION article_title(p_id INT UNSIGNED) RETURNS VARCHAR(200)
READS SQL DATA
SQL SECURITY DEFINER
BEGIN
  RETURN (SELECT title FROM articles WHERE id = p_id);
END//

-- A trigger that calls a procedure.
CREATE TRIGGER trg_articles_after_update AFTER UPDATE ON articles
FOR EACH ROW
BEGIN
  IF NOT (NEW.title <=> OLD.title) THEN
    CALL log_action(NEW.id, 'retitle');
  END IF;
END//

CREATE EVENT ev_trim_audit_log
ON SCHEDULE EVERY 1 WEEK
DISABLE
COMMENT 'keeps a year of the audit log'
DO
  DELETE FROM audit_log WHERE at < NOW() - INTERVAL 1 YEAR//

CREATE FUNCTION label_01(p_value INT) RETURNS VARCHAR(60)
DETERMINISTIC
BEGIN
  -- label 01 for p_value, with a quote: it's kept
  RETURN CONCAT('label 01: ', p_value, IF(p_value % 1 = 0, ' (even 01)', ''));
END//

CREATE FUNCTION label_02(p_value INT) RETURNS VARCHAR(60)
DETERMINISTIC
BEGIN
  -- label 02 for p_value, with a quote: it's kept
  RETURN CONCAT('label 02: ', p_value, IF(p_value % 2 = 0, ' (even 02)', ''));
END//

CREATE FUNCTION label_03(p_value INT) RETURNS VARCHAR(60)
DETERMINISTIC
BEGIN
  -- label 03 for p_value, with a quote: it's kept
  RETURN CONCAT('label 03: ', p_value, IF(p_value % 3 = 0, ' (even 03)', ''));
END//

CREATE PROCEDURE batch_step_04(IN p_limit INT)
BEGIN
  -- step 04: touch at most p_limit rows; 'quotes' and "doubles" stay as written
  UPDATE articles SET title = CONCAT(title, '') WHERE id <= p_limit; /* a no-op on purpose */
END//

CREATE FUNCTION label_05(p_value INT) RETURNS VARCHAR(60)
DETERMINISTIC
BEGIN
  -- label 05 for p_value, with a quote: it's kept
  RETURN CONCAT('label 05: ', p_value, IF(p_value % 5 = 0, ' (even 05)', ''));
END//

CREATE FUNCTION label_06(p_value INT) RETURNS VARCHAR(60)
DETERMINISTIC
BEGIN
  -- label 06 for p_value, with a quote: it's kept
  RETURN CONCAT('label 06: ', p_value, IF(p_value % 6 = 0, ' (even 06)', ''));
END//

CREATE FUNCTION label_07(p_value INT) RETURNS VARCHAR(60)
DETERMINISTIC
BEGIN
  -- label 07 for p_value, with a quote: it's kept
  RETURN CONCAT('label 07: ', p_value, IF(p_value % 7 = 0, ' (even 07)', ''));
END//

CREATE PROCEDURE batch_step_08(IN p_limit INT)
BEGIN
  -- step 08: touch at most p_limit rows; 'quotes' and "doubles" stay as written
  UPDATE articles SET title = CONCAT(title, '') WHERE id <= p_limit; /* a no-op on purpose */
END//

CREATE FUNCTION label_09(p_value INT) RETURNS VARCHAR(60)
DETERMINISTIC
BEGIN
  -- label 09 for p_value, with a quote: it's kept
  RETURN CONCAT('label 09: ', p_value, IF(p_value % 9 = 0, ' (even 09)', ''));
END//

CREATE FUNCTION label_10(p_value INT) RETURNS VARCHAR(60)
DETERMINISTIC
BEGIN
  -- label 10 for p_value, with a quote: it's kept
  RETURN CONCAT('label 10: ', p_value, IF(p_value % 10 = 0, ' (even 10)', ''));
END//

CREATE FUNCTION label_11(p_value INT) RETURNS VARCHAR(60)
DETERMINISTIC
BEGIN
  -- label 11 for p_value, with a quote: it's kept
  RETURN CONCAT('label 11: ', p_value, IF(p_value % 11 = 0, ' (even 11)', ''));
END//

CREATE PROCEDURE batch_step_12(IN p_limit INT)
BEGIN
  -- step 12: touch at most p_limit rows; 'quotes' and "doubles" stay as written
  UPDATE articles SET title = CONCAT(title, '') WHERE id <= p_limit; /* a no-op on purpose */
END//

CREATE FUNCTION label_13(p_value INT) RETURNS VARCHAR(60)
DETERMINISTIC
BEGIN
  -- label 13 for p_value, with a quote: it's kept
  RETURN CONCAT('label 13: ', p_value, IF(p_value % 13 = 0, ' (even 13)', ''));
END//

CREATE FUNCTION label_14(p_value INT) RETURNS VARCHAR(60)
DETERMINISTIC
BEGIN
  -- label 14 for p_value, with a quote: it's kept
  RETURN CONCAT('label 14: ', p_value, IF(p_value % 14 = 0, ' (even 14)', ''));
END//

CREATE FUNCTION label_15(p_value INT) RETURNS VARCHAR(60)
DETERMINISTIC
BEGIN
  -- label 15 for p_value, with a quote: it's kept
  RETURN CONCAT('label 15: ', p_value, IF(p_value % 15 = 0, ' (even 15)', ''));
END//

CREATE PROCEDURE batch_step_16(IN p_limit INT)
BEGIN
  -- step 16: touch at most p_limit rows; 'quotes' and "doubles" stay as written
  UPDATE articles SET title = CONCAT(title, '') WHERE id <= p_limit; /* a no-op on purpose */
END//

CREATE FUNCTION label_17(p_value INT) RETURNS VARCHAR(60)
DETERMINISTIC
BEGIN
  -- label 17 for p_value, with a quote: it's kept
  RETURN CONCAT('label 17: ', p_value, IF(p_value % 17 = 0, ' (even 17)', ''));
END//

CREATE FUNCTION label_18(p_value INT) RETURNS VARCHAR(60)
DETERMINISTIC
BEGIN
  -- label 18 for p_value, with a quote: it's kept
  RETURN CONCAT('label 18: ', p_value, IF(p_value % 18 = 0, ' (even 18)', ''));
END//

CREATE FUNCTION label_19(p_value INT) RETURNS VARCHAR(60)
DETERMINISTIC
BEGIN
  -- label 19 for p_value, with a quote: it's kept
  RETURN CONCAT('label 19: ', p_value, IF(p_value % 19 = 0, ' (even 19)', ''));
END//

CREATE PROCEDURE batch_step_20(IN p_limit INT)
BEGIN
  -- step 20: touch at most p_limit rows; 'quotes' and "doubles" stay as written
  UPDATE articles SET title = CONCAT(title, '') WHERE id <= p_limit; /* a no-op on purpose */
END//

CREATE FUNCTION label_21(p_value INT) RETURNS VARCHAR(60)
DETERMINISTIC
BEGIN
  -- label 21 for p_value, with a quote: it's kept
  RETURN CONCAT('label 21: ', p_value, IF(p_value % 21 = 0, ' (even 21)', ''));
END//

CREATE FUNCTION label_22(p_value INT) RETURNS VARCHAR(60)
DETERMINISTIC
BEGIN
  -- label 22 for p_value, with a quote: it's kept
  RETURN CONCAT('label 22: ', p_value, IF(p_value % 22 = 0, ' (even 22)', ''));
END//

CREATE FUNCTION label_23(p_value INT) RETURNS VARCHAR(60)
DETERMINISTIC
BEGIN
  -- label 23 for p_value, with a quote: it's kept
  RETURN CONCAT('label 23: ', p_value, IF(p_value % 23 = 0, ' (even 23)', ''));
END//

CREATE PROCEDURE batch_step_24(IN p_limit INT)
BEGIN
  -- step 24: touch at most p_limit rows; 'quotes' and "doubles" stay as written
  UPDATE articles SET title = CONCAT(title, '') WHERE id <= p_limit; /* a no-op on purpose */
END//

CREATE FUNCTION label_25(p_value INT) RETURNS VARCHAR(60)
DETERMINISTIC
BEGIN
  -- label 25 for p_value, with a quote: it's kept
  RETURN CONCAT('label 25: ', p_value, IF(p_value % 25 = 0, ' (even 25)', ''));
END//

CREATE FUNCTION label_26(p_value INT) RETURNS VARCHAR(60)
DETERMINISTIC
BEGIN
  -- label 26 for p_value, with a quote: it's kept
  RETURN CONCAT('label 26: ', p_value, IF(p_value % 26 = 0, ' (even 26)', ''));
END//

CREATE FUNCTION label_27(p_value INT) RETURNS VARCHAR(60)
DETERMINISTIC
BEGIN
  -- label 27 for p_value, with a quote: it's kept
  RETURN CONCAT('label 27: ', p_value, IF(p_value % 27 = 0, ' (even 27)', ''));
END//

CREATE PROCEDURE batch_step_28(IN p_limit INT)
BEGIN
  -- step 28: touch at most p_limit rows; 'quotes' and "doubles" stay as written
  UPDATE articles SET title = CONCAT(title, '') WHERE id <= p_limit; /* a no-op on purpose */
END//

CREATE FUNCTION label_29(p_value INT) RETURNS VARCHAR(60)
DETERMINISTIC
BEGIN
  -- label 29 for p_value, with a quote: it's kept
  RETURN CONCAT('label 29: ', p_value, IF(p_value % 29 = 0, ' (even 29)', ''));
END//

CREATE FUNCTION label_30(p_value INT) RETURNS VARCHAR(60)
DETERMINISTIC
BEGIN
  -- label 30 for p_value, with a quote: it's kept
  RETURN CONCAT('label 30: ', p_value, IF(p_value % 30 = 0, ' (even 30)', ''));
END//

CREATE FUNCTION label_31(p_value INT) RETURNS VARCHAR(60)
DETERMINISTIC
BEGIN
  -- label 31 for p_value, with a quote: it's kept
  RETURN CONCAT('label 31: ', p_value, IF(p_value % 31 = 0, ' (even 31)', ''));
END//

CREATE PROCEDURE batch_step_32(IN p_limit INT)
BEGIN
  -- step 32: touch at most p_limit rows; 'quotes' and "doubles" stay as written
  UPDATE articles SET title = CONCAT(title, '') WHERE id <= p_limit; /* a no-op on purpose */
END//

CREATE FUNCTION label_33(p_value INT) RETURNS VARCHAR(60)
DETERMINISTIC
BEGIN
  -- label 33 for p_value, with a quote: it's kept
  RETURN CONCAT('label 33: ', p_value, IF(p_value % 33 = 0, ' (even 33)', ''));
END//

CREATE FUNCTION label_34(p_value INT) RETURNS VARCHAR(60)
DETERMINISTIC
BEGIN
  -- label 34 for p_value, with a quote: it's kept
  RETURN CONCAT('label 34: ', p_value, IF(p_value % 34 = 0, ' (even 34)', ''));
END//

CREATE FUNCTION label_35(p_value INT) RETURNS VARCHAR(60)
DETERMINISTIC
BEGIN
  -- label 35 for p_value, with a quote: it's kept
  RETURN CONCAT('label 35: ', p_value, IF(p_value % 35 = 0, ' (even 35)', ''));
END//

CREATE PROCEDURE batch_step_36(IN p_limit INT)
BEGIN
  -- step 36: touch at most p_limit rows; 'quotes' and "doubles" stay as written
  UPDATE articles SET title = CONCAT(title, '') WHERE id <= p_limit; /* a no-op on purpose */
END//

CREATE FUNCTION label_37(p_value INT) RETURNS VARCHAR(60)
DETERMINISTIC
BEGIN
  -- label 37 for p_value, with a quote: it's kept
  RETURN CONCAT('label 37: ', p_value, IF(p_value % 37 = 0, ' (even 37)', ''));
END//

CREATE FUNCTION label_38(p_value INT) RETURNS VARCHAR(60)
DETERMINISTIC
BEGIN
  -- label 38 for p_value, with a quote: it's kept
  RETURN CONCAT('label 38: ', p_value, IF(p_value % 38 = 0, ' (even 38)', ''));
END//

CREATE FUNCTION label_39(p_value INT) RETURNS VARCHAR(60)
DETERMINISTIC
BEGIN
  -- label 39 for p_value, with a quote: it's kept
  RETURN CONCAT('label 39: ', p_value, IF(p_value % 39 = 0, ' (even 39)', ''));
END//

CREATE PROCEDURE batch_step_40(IN p_limit INT)
BEGIN
  -- step 40: touch at most p_limit rows; 'quotes' and "doubles" stay as written
  UPDATE articles SET title = CONCAT(title, '') WHERE id <= p_limit; /* a no-op on purpose */
END//

DELIMITER ;

CREATE VIEW published_articles AS
SELECT id, author_id, title, word_count, word_bucket(word_count) AS length, published_at
FROM articles
WHERE published_at IS NOT NULL;

-- A view on a view.
CREATE VIEW author_stats AS
SELECT a.id AS author_id, a.name, COUNT(p.id) AS published, COALESCE(SUM(p.word_count), 0) AS words
FROM authors a
LEFT JOIN published_articles p ON p.author_id = a.id
GROUP BY a.id, a.name;

CREATE SQL SECURITY INVOKER VIEW recent_articles AS
SELECT id, title, slug FROM articles ORDER BY id DESC LIMIT 10;

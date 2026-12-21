-- Awkward data: identifiers that need quoting, binary, 4-byte UTF-8, NULLs,
-- zero dates and empty tables. Rerunnable.
SET NAMES utf8mb4;
SET SESSION sql_mode = '';

DROP TABLE IF EXISTS `odd name-with spaces`, `empty_table`;

CREATE TABLE `odd name-with spaces` (
  `id` INT NOT NULL,
  `select` VARCHAR(50) NULL,
  `back``tick` VARCHAR(50) NULL,
  `blob_col` BLOB NULL,
  `emoji` VARCHAR(50) CHARACTER SET utf8mb4 NULL,
  `zero_date` DATE NOT NULL DEFAULT '0000-00-00',
  `json_col` JSON NULL,
  `bits` BIT(8) NULL,
  PRIMARY KEY (`id`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

INSERT INTO `odd name-with spaces` VALUES
  (1, 'plain', 'x', UNHEX('00FF10200D0A1A27225C'), '🦀 crab', '0000-00-00', '{"a": [1, 2, 3]}', b'10100101'),
  (2, NULL, NULL, NULL, NULL, '2024-02-29', NULL, NULL),
  (3, 'quote '' and "double" and \\ backslash', 'line\nbreak', '', 'DEFINER=`root`@`%` looks like a clause', '0000-00-00', '[]', b'0');

CREATE TABLE `empty_table` (
  id INT NOT NULL AUTO_INCREMENT,
  note TEXT NULL,
  PRIMARY KEY (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 AUTO_INCREMENT=1000;

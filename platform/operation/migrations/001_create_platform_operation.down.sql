-- Reverse 001_create_platform_operation.
-- Dropped in dependency order: decisions reference requirements, and both
-- reference platform_operation.
DROP TABLE IF EXISTS platform_operation_decision;
DROP TABLE IF EXISTS platform_operation_requirement;
DROP TABLE IF EXISTS platform_operation_attempt;
DROP TABLE IF EXISTS platform_operation;

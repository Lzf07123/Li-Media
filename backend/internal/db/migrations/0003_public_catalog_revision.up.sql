CREATE TABLE public.public_catalog_revision (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    revision bigint NOT NULL DEFAULT 0
);
INSERT INTO public.public_catalog_revision DEFAULT VALUES;

CREATE FUNCTION public.update_public_catalog_revision() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    UPDATE public.public_catalog_revision
    SET revision = txid_current()
    WHERE singleton AND revision <> txid_current();
    RETURN NULL;
END;
$$;

-- 与公开条件在同一事务内更新。延迟到提交阶段,避免在处理媒体期间持有版本行锁。
CREATE CONSTRAINT TRIGGER public_catalog_memories_changed
AFTER INSERT OR DELETE OR UPDATE OF id, title, description, location, kind, status, thumbnail_path
ON public.memories DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW EXECUTE FUNCTION public.update_public_catalog_revision();

CREATE CONSTRAINT TRIGGER public_catalog_files_changed
AFTER INSERT OR DELETE OR UPDATE OF id, memory_id, source, remote_state, thumbnail_state, stream_state, browser_compatibility
ON public.memory_files DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW EXECUTE FUNCTION public.update_public_catalog_revision();

CREATE CONSTRAINT TRIGGER public_catalog_derivatives_added
AFTER INSERT ON public.memory_derivative_caches DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW WHEN (NEW.max_size = 240 AND NEW.status = 'ready')
EXECUTE FUNCTION public.update_public_catalog_revision();

CREATE CONSTRAINT TRIGGER public_catalog_derivatives_removed
AFTER DELETE ON public.memory_derivative_caches DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW WHEN (OLD.max_size = 240 AND OLD.status = 'ready')
EXECUTE FUNCTION public.update_public_catalog_revision();

CREATE CONSTRAINT TRIGGER public_catalog_derivatives_changed
AFTER UPDATE OF memory_file_id, max_size, derivative_version, status
ON public.memory_derivative_caches DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW WHEN (
    ((OLD.max_size = 240 AND OLD.status = 'ready') OR (NEW.max_size = 240 AND NEW.status = 'ready'))
    AND (OLD.memory_file_id, OLD.max_size, OLD.derivative_version, OLD.status)
        IS DISTINCT FROM (NEW.memory_file_id, NEW.max_size, NEW.derivative_version, NEW.status)
)
EXECUTE FUNCTION public.update_public_catalog_revision();

CREATE TRIGGER public_catalog_memories_truncated AFTER TRUNCATE ON public.memories
FOR EACH STATEMENT EXECUTE FUNCTION public.update_public_catalog_revision();
CREATE TRIGGER public_catalog_files_truncated AFTER TRUNCATE ON public.memory_files
FOR EACH STATEMENT EXECUTE FUNCTION public.update_public_catalog_revision();
CREATE TRIGGER public_catalog_derivatives_truncated AFTER TRUNCATE ON public.memory_derivative_caches
FOR EACH STATEMENT EXECUTE FUNCTION public.update_public_catalog_revision();

-- Copyright (c) Microsoft Corporation.
-- Licensed under the MIT License.

CREATE TABLE IF NOT EXISTS "public"."sample_chunks" (
 namespace text NOT NULL, knowledge_base_uid text NOT NULL, generation bigint NOT NULL CHECK (generation > 0),
 configuration_uid text NOT NULL, configuration_digest text NOT NULL,
 document_id text NOT NULL, chunk_id text NOT NULL, content text NOT NULL, source_uri text NOT NULL,
 location text NOT NULL, metadata jsonb NOT NULL DEFAULT '{}', embedding public.vector(1536) NOT NULL,
 PRIMARY KEY(namespace, knowledge_base_uid, generation, configuration_uid, configuration_digest, document_id, chunk_id));
CREATE TABLE IF NOT EXISTS public.kognition_knowledge_operations (
 table_name text NOT NULL, namespace text NOT NULL, knowledge_base_uid text NOT NULL, generation bigint NOT NULL,
 configuration_uid text NOT NULL, configuration_digest text NOT NULL, operation_id text NOT NULL,
 source_digest text NOT NULL, content_digest text NOT NULL, document_count bigint NOT NULL,
 chunk_count bigint NOT NULL, deleted boolean NOT NULL DEFAULT false,
 PRIMARY KEY(table_name, namespace, knowledge_base_uid, generation, configuration_uid, configuration_digest));

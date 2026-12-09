--
-- PostgreSQL database cluster dump
--

\restrict 7f3c9d2a5b8e1f4c6a0d9e2b7c5f8a1d

SET default_transaction_read_only = off;

SET client_encoding = 'UTF8';
SET standard_conforming_strings = on;

--
-- Roles
--

CREATE ROLE immich;
ALTER ROLE immich WITH SUPERUSER INHERIT NOCREATEROLE NOCREATEDB LOGIN NOREPLICATION NOBYPASSRLS;
ALTER ROLE immich WITH PASSWORD 'SCRAM-SHA-256$4096:c2FsdA==$c3RhbXA=:c2lnbmF0dXJl';
CREATE ROLE postgres;
ALTER ROLE postgres WITH SUPERUSER INHERIT CREATEROLE CREATEDB LOGIN NOREPLICATION NOBYPASSRLS;

--
-- Databases
--

--
-- Database "legacy_photos" 
--

-- 
CREATE DATABASE legacy_photos WITH TEMPLATE = template0 ENCODING = 'UTF8' LOCALE = 'en_US.utf8';
ALTER DATABASE legacy_photos OWNER TO postgres;

--
-- Database "immich" 
--

-- 
CREATE DATABASE immich WITH TEMPLATE = template0 ENCODING = 'UTF8' LOCALE = 'en_US.utf8';
ALTER DATABASE immich OWNER TO immich;

--
-- Database "template1" 
--

-- 
CREATE DATABASE template1 WITH TEMPLATE = template0 ENCODING = 'UTF8' LOCALE = 'en_US.utf8';
ALTER DATABASE template1 OWNER TO postgres;

\connect legacy_photos

SET default_transaction_read_only = off;

SET client_encoding = 'UTF8';
SET standard_conforming_strings = on;

--
-- PostgreSQL database dump
--

-- Dumped from database version 14.19
-- Dumped by pg_dump version 14.19

SET statement_timeout = 0;
SET lock_timeout = 0;
SET idle_in_transaction_session_timeout = 0;
SET client_encoding = 'UTF8';
SET standard_conforming_strings = on;
SELECT pg_catalog.set_config('search_path', '', false);
SET check_function_bodies = false;
SET xmloption = content;
SET client_min_messages = warning;
SET row_security = off;

--
-- Name: legacy; Type: SCHEMA; Schema: -; Owner: -
--

CREATE SCHEMA legacy;

SET default_tablespace = '';

SET default_table_access_method = heap;

--
-- Name: user; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public."user" (
    id uuid NOT NULL,
    email character varying(255) NOT NULL,
    name character varying(255)
);

--
-- Data for Name: user; Type: TABLE DATA; Schema: public; Owner: -
--

COPY public."user" (id, email, name) FROM stdin;
99999999-0000-4000-8000-000000000001	decoy@legacy.invalid	Decoy User
\.

--
-- Name: asset; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.asset (
    id uuid NOT NULL,
    "ownerId" uuid,
    "originalPath" character varying(2147483647) NOT NULL
);

--
-- Data for Name: asset; Type: TABLE DATA; Schema: public; Owner: -
--

COPY public.asset (id, "ownerId", "originalPath") FROM stdin;
99999999-0000-4000-8000-000000000002	99999999-0000-4000-8000-000000000001	/data/library/decoy/decoy.jpg
\.

--
-- Name: album; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.album (
    id uuid NOT NULL,
    "ownerId" uuid,
    "albumName" character varying(255) NOT NULL
);

--
-- Data for Name: album; Type: TABLE DATA; Schema: public; Owner: -
--

COPY public.album (id, "ownerId", "albumName") FROM stdin;
99999999-0000-4000-8000-000000000003	99999999-0000-4000-8000-000000000001	Legacy Album
\.

--
-- Name: person; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.person (
    id uuid NOT NULL,
    "ownerId" uuid,
    name character varying(255)
);

--
-- Data for Name: person; Type: TABLE DATA; Schema: public; Owner: -
--

COPY public.person (id, "ownerId", name) FROM stdin;
99999999-0000-4000-8000-000000000004	99999999-0000-4000-8000-000000000001	Decoy Person
\.

--
-- PostgreSQL database dump complete
--

\connect immich

SET default_transaction_read_only = off;

SET client_encoding = 'UTF8';
SET standard_conforming_strings = on;

--
-- PostgreSQL database dump
--

-- Dumped from database version 14.19
-- Dumped by pg_dump version 14.19

SET statement_timeout = 0;
SET lock_timeout = 0;
SET idle_in_transaction_session_timeout = 0;
SET client_encoding = 'UTF8';
SET standard_conforming_strings = on;
SELECT pg_catalog.set_config('search_path', '', false);
SET check_function_bodies = false;
SET xmloption = content;
SET client_min_messages = warning;
SET row_security = off;

CREATE SCHEMA immich;

SET default_tablespace = '';

SET default_table_access_method = heap;

--
-- Name: user; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public."user" (
    id uuid NOT NULL,
    email character varying(255) NOT NULL,
    name character varying(255) NOT NULL,
    password character varying(255) NOT NULL,
    "isAdmin" boolean NOT NULL,
    "storageLabel" character varying(255),
    "quotaSizeInBytes" bigint,
    "createdAt" timestamp with time zone NOT NULL,
    "updatedAt" timestamp with time zone NOT NULL
);

--
-- Data for Name: user; Type: TABLE DATA; Schema: public; Owner: -
--

COPY public."user" (id, email, name, password, "isAdmin", "storageLabel", "quotaSizeInBytes", "createdAt", "updatedAt") FROM stdin;
11111111-1111-4111-8111-111111111111	admin@example.com	Admin	$2b$10$abcdefghijklmnopqrstuv	t	admin	\N	2024-01-01 10:00:00+00	2024-01-02 10:00:00+00
\.

--
-- Name: asset; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.asset (
    id uuid NOT NULL,
    "deviceAssetId" character varying NOT NULL,
    "ownerId" uuid NOT NULL,
    "deviceId" character varying NOT NULL,
    type character varying NOT NULL,
    "originalPath" character varying NOT NULL,
    "originalFileName" character varying NOT NULL,
    "originalMimeType" character varying,
    thumbhash bytea,
    "fileCreatedAt" timestamp with time zone NOT NULL,
    "fileModifiedAt" timestamp with time zone NOT NULL,
    "localDateTime" timestamp without time zone NOT NULL,
    "updatedAt" timestamp with time zone NOT NULL,
    "isFavorite" boolean NOT NULL,
    "isArchived" boolean NOT NULL,
    "isTrashed" boolean NOT NULL,
    duration character varying,
    checksum bytea,
    "isExternal" boolean NOT NULL
);

--
-- Data for Name: asset; Type: TABLE DATA; Schema: public; Owner: -
--

COPY public.asset (id, "deviceAssetId", "ownerId", "deviceId", type, "originalPath", "originalFileName", "originalMimeType", thumbhash, "fileCreatedAt", "fileModifiedAt", "localDateTime", "updatedAt", "isFavorite", "isArchived", "isTrashed", duration, checksum, "isExternal") FROM stdin;
aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa	device-a1	11111111-1111-4111-8111-111111111111	phone	IMAGE	/data/library/ab/cd/aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa.jpg	IMG_0001.jpg	image/jpeg	\\x0102ff	2024-05-01 12:34:56.123+00	2024-05-02 08:00:00+00	2024-05-01 12:34:56.123	2024-05-02 08:00:00+00	t	f	f	\N	\\x0123456789abcdef0123456789abcdef01234567	f
bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb	device-a2	11111111-1111-4111-8111-111111111111	phone	VIDEO	/usr/src/app/library/ab/cd/bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb.mp4	clip.mp4	video/mp4	\N	2024-06-01 09:00:00+00	2024-06-01 09:00:00+00	2024-06-01 09:00:00	2024-06-01 09:05:00+00	f	f	f	0:00:12.345	\N	f
\.

--
-- Name: asset_exif; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.asset_exif (
    "assetId" uuid NOT NULL,
    description text,
    "exifImageWidth" integer,
    "exifImageHeight" integer,
    "fileSizeInByte" bigint,
    orientation character varying(255),
    "dateTimeOriginal" timestamp with time zone,
    "modifyDate" timestamp with time zone,
    "timeZone" character varying(255),
    latitude double precision,
    longitude double precision,
    city character varying(255),
    state character varying(255),
    country character varying(255),
    make character varying(255),
    model character varying(255),
    "lensModel" character varying(255),
    "fNumber" double precision,
    "focalLength" double precision,
    iso integer,
    "exposureTime" character varying(255),
    profile character varying(255),
    rating integer,
    fps double precision,
    "updatedAt" timestamp with time zone NOT NULL
);

--
-- Data for Name: asset_exif; Type: TABLE DATA; Schema: public; Owner: -
--

COPY public.asset_exif ("assetId", description, "exifImageWidth", "exifImageHeight", "fileSizeInByte", orientation, "dateTimeOriginal", "modifyDate", "timeZone", latitude, longitude, city, state, country, make, model, "lensModel", "fNumber", "focalLength", iso, "exposureTime", profile, rating, fps, "updatedAt") FROM stdin;
aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa	Sunset\\tin Paris	4032	3024	2048000	1	2024-05-01 12:34:56+00	\N	Europe/Paris	48.8584	2.2945	Paris	\N	France	Apple	iPhone 15	\N	1.78	6.86	100	1/120	\N	\N	\N	2024-05-02 08:00:00+00
\.

--
-- Name: album; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.album (
    id uuid NOT NULL,
    "ownerId" uuid NOT NULL,
    "albumName" character varying NOT NULL,
    description text,
    "albumThumbnailAssetId" uuid,
    "isActivityEnabled" boolean NOT NULL,
    "order" character varying NOT NULL,
    "createdAt" timestamp with time zone NOT NULL,
    "updatedAt" timestamp with time zone NOT NULL
);

--
-- Data for Name: album; Type: TABLE DATA; Schema: public; Owner: -
--

COPY public.album (id, "ownerId", "albumName", description, "albumThumbnailAssetId", "isActivityEnabled", "order", "createdAt", "updatedAt") FROM stdin;
cccccccc-cccc-4ccc-8ccc-cccccccccccc	11111111-1111-4111-8111-111111111111	Summer	Holidays	aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa	t	asc	2024-05-01 10:00:00+00	2024-05-02 10:00:00+00
\.

--
-- Name: person; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.person (
    id uuid NOT NULL,
    "ownerId" uuid NOT NULL,
    name character varying(255) NOT NULL,
    "birthDate" timestamp with time zone,
    "isHidden" boolean NOT NULL,
    "isFavorite" boolean NOT NULL,
    color character varying(255),
    "faceAssetId" uuid,
    "createdAt" timestamp with time zone NOT NULL,
    "updatedAt" timestamp with time zone NOT NULL
);

--
-- Data for Name: person; Type: TABLE DATA; Schema: public; Owner: -
--

COPY public.person (id, "ownerId", name, "birthDate", "isHidden", "isFavorite", color, "faceAssetId", "createdAt", "updatedAt") FROM stdin;
dddddddd-dddd-4ddd-8ddd-dddddddddddd	11111111-1111-4111-8111-111111111111	Alice	\N	f	t	#6b7280	\N	2024-02-01 10:00:00+00	2024-03-01 10:00:00+00
\.

--
-- Name: smart_search; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.smart_search (
    id uuid NOT NULL,
    "assetId" uuid NOT NULL,
    embedding vector(512)
);

--
-- Data for Name: smart_search; Type: TABLE DATA; Schema: public; Owner: -
--

COPY public.smart_search (id, "assetId", embedding) FROM stdin;
88888888-8888-4888-8888-888888888888	aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa	[0.1,0.2,0.3]
\.

--
-- PostgreSQL database dump complete
--

\connect template1

SET default_transaction_read_only = off;

--
-- PostgreSQL database dump
--

SET statement_timeout = 0;

--
-- PostgreSQL database dump complete
--

\unrestrict 7f3c9d2a5b8e1f4c6a0d9e2b7c5f8a1d

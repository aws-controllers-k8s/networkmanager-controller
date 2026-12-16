# Copyright Amazon.com Inc. or its affiliates. All Rights Reserved.
#
# Licensed under the Apache License, Version 2.0 (the "License"). You may
# not use this file except in compliance with the License. A copy of the
# License is located at
#
# 	 http://aws.amazon.com/apache2.0/
#
# or in the "license" file accompanying this file. This file is distributed
# on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either
# express or implied. See the License for the specific language governing
# permissions and limitations under the License.

"""Integration tests for the VPCAttachment API.

The Global Network, Core Network and auto-accept policy, VPC, and subnets are
created by service_bootstrap.py and removed by service_cleanup.py. The ACK
controller under test owns only the VPC attachment custom resource.
"""

import logging
import time

import pytest
from acktest import tags
from acktest.k8s import resource as k8s
from acktest.resources import random_suffix_name

from e2e import CRD_GROUP, CRD_VERSION, load_networkmanager_resource, service_marker
from e2e.bootstrap_resources import get_bootstrap_resources
from e2e.replacement_values import REPLACEMENT_VALUES
from e2e.tests.helper import NetworkManagerValidator

LOGGER = logging.getLogger(__name__)


VPC_ATTACHMENT_RESOURCE_PLURAL = "vpcattachments"
CREATE_WAIT_AFTER_SECONDS = 15
DELETE_WAIT_PERIODS = 180
DELETE_POLL_SECONDS = 10
MODIFY_WAIT_AFTER_SECONDS = 20
TAG_WAIT_PERIODS = 120
TAG_POLL_SECONDS = 5
TRANSITION_WAIT_PERIODS = 30
TRANSITION_POLL_SECONDS = 2
INITIAL_TAGS = [{"key": "initialtagkey", "value": "initialtagvalue"}]
TRANSITION_TAGS = [{"key": "transitiontagkey", "value": "transitiontagvalue"}]


def wait_for_attachment_tags(
    networkmanager_client,
    attachment_id,
    expected,
    absent=(),
):
    for _ in range(TAG_WAIT_PERIODS):
        attachment = networkmanager_client.get_vpc_attachment(
            AttachmentId=attachment_id,
        )["VpcAttachment"]["Attachment"]
        actual = {tag["Key"]: tag["Value"] for tag in attachment.get("Tags", [])}
        if all(actual.get(key) == value for key, value in expected.items()) and all(
            key not in actual for key in absent
        ):
            return attachment["Tags"]
        time.sleep(TAG_POLL_SECONDS)
    raise AssertionError(
        f"Timed out waiting for attachment tags: expected={expected}, absent={absent}"
    )


@pytest.fixture
def simple_vpc_attachment(networkmanager_client):
    resources = get_bootstrap_resources()
    resource_name = random_suffix_name("vpc-attachment-ack-test", 31)

    replacements = REPLACEMENT_VALUES.copy()
    replacements["VPC_ATTACHMENT_NAME"] = resource_name
    replacements["CORE_NETWORK_ID"] = resources.CoreNetworkId
    replacements["VPC_ARN"] = resources.VpcArn
    replacements["SUBNET_ARN_1"] = resources.SubnetArn1
    replacements["TAG_KEY"] = "initialtagkey"
    replacements["TAG_VALUE"] = "initialtagvalue"

    resource_data = load_networkmanager_resource(
        "vpc_attachment",
        additional_replacements=replacements,
    )
    LOGGER.debug(resource_data)

    ref = k8s.CustomResourceReference(
        CRD_GROUP,
        CRD_VERSION,
        VPC_ATTACHMENT_RESOURCE_PLURAL,
        resource_name,
        namespace="default",
    )
    k8s.create_custom_resource(ref, resource_data)
    time.sleep(CREATE_WAIT_AFTER_SECONDS)

    cr = k8s.wait_resource_consumed_by_controller(ref)
    assert cr is not None
    assert k8s.get_resource_exists(ref)

    # A status object only confirms that the controller consumed the CR. Wait
    # for creation to complete before exposing the generated attachment ID.
    assert k8s.wait_on_condition(ref, "ACK.ResourceSynced", "True", wait_periods=10)
    cr = k8s.get_resource(ref)
    assert cr.get("status", {}).get("attachmentID")

    yield (ref, cr)

    attachment_id = cr.get("status", {}).get("attachmentID")
    if k8s.get_resource_exists(ref):
        _, deleted = k8s.delete_custom_resource(
            ref,
            DELETE_WAIT_PERIODS,
            DELETE_POLL_SECONDS,
        )
        assert deleted
    if attachment_id:
        NetworkManagerValidator(networkmanager_client).assert_vpc_attachment(
            attachment_id,
            exists=False,
        )


def assert_not_terminal(ref):
    condition = k8s.get_resource_condition(ref, "ACK.Terminal")
    assert condition is None or condition.get("status") != "True", condition


def wait_for_attachment_not_available(networkmanager_client, attachment_id):
    for _ in range(TRANSITION_WAIT_PERIODS):
        state = networkmanager_client.get_vpc_attachment(
            AttachmentId=attachment_id,
        )["VpcAttachment"]["Attachment"]["State"]
        if state != "AVAILABLE":
            return state
        time.sleep(TRANSITION_POLL_SECONDS)
    LOGGER.info("Attachment %s stayed AVAILABLE during the update", attachment_id)
    return None


@service_marker
@pytest.mark.canary
class TestVPCAttachment:
    def test_crud(self, networkmanager_client, simple_vpc_attachment):
        """Exercises the complete VpcAttachment lifecycle sequentially.

        A VPC can have only one Core Network attachment, so creation, updates,
        and deletion share one resource lifecycle.
        """
        (ref, cr) = simple_vpc_attachment
        resources = get_bootstrap_resources()
        networkmanager_validator = NetworkManagerValidator(networkmanager_client)

        attachment_id = cr["status"]["attachmentID"]
        assert k8s.wait_on_condition(ref, "ACK.ResourceSynced", "True", wait_periods=1)
        assert_not_terminal(ref)

        networkmanager_validator.assert_vpc_attachment(attachment_id)
        vpc_attachment = networkmanager_validator.get_vpc_attachment(attachment_id)
        assert vpc_attachment["Attachment"]["State"] == "AVAILABLE"
        assert vpc_attachment["Attachment"]["CoreNetworkId"] == resources.CoreNetworkId
        assert resources.SubnetArn1 in vpc_attachment["SubnetArns"]
        assert vpc_attachment["Options"]["ApplianceModeSupport"] is False
        assert vpc_attachment["Options"]["DnsSupport"] is True
        assert vpc_attachment["Options"]["Ipv6Support"] is False
        assert vpc_attachment["Options"]["SecurityGroupReferencingSupport"] is True

        tags.assert_ack_system_tags(tags=vpc_attachment["Attachment"]["Tags"])
        tags.assert_equal_without_ack_tags(
            expected={"initialtagkey": "initialtagvalue"},
            actual=vpc_attachment["Attachment"]["Tags"],
        )

        # A non-tag update must not clear spec.tags or the AWS tags, because
        # the UpdateVpcAttachment response omits attachment tags.
        k8s.patch_custom_resource(ref, {"spec": {"options": {"dnsSupport": False}}})
        time.sleep(MODIFY_WAIT_AFTER_SECONDS)
        assert k8s.wait_on_condition(ref, "ACK.ResourceSynced", "True", wait_periods=10)
        assert_not_terminal(ref)

        vpc_attachment = networkmanager_validator.get_vpc_attachment(attachment_id)
        assert vpc_attachment["Options"]["DnsSupport"] is False
        assert vpc_attachment["Options"]["ApplianceModeSupport"] is False
        assert vpc_attachment["Options"]["Ipv6Support"] is False
        assert vpc_attachment["Options"]["SecurityGroupReferencingSupport"] is True
        assert k8s.get_resource(ref)["spec"]["tags"] == INITIAL_TAGS
        tags.assert_equal_without_ack_tags(
            expected={"initialtagkey": "initialtagvalue"},
            actual=vpc_attachment["Attachment"]["Tags"],
        )

        # UpdateVpcAttachment models subnet membership as exact additions and
        # removals. Adding SubnetArn2 must preserve SubnetArn1. A second update
        # sent while the attachment is updating must requeue, not go Terminal.
        updates = {
            "spec": {"subnetARNs": [resources.SubnetArn1, resources.SubnetArn2]},
        }
        k8s.patch_custom_resource(ref, updates)
        wait_for_attachment_not_available(networkmanager_client, attachment_id)
        k8s.patch_custom_resource(ref, {"spec": {"options": {"dnsSupport": True}}})
        assert_not_terminal(ref)
        time.sleep(MODIFY_WAIT_AFTER_SECONDS)
        assert_not_terminal(ref)
        assert k8s.wait_on_condition(ref, "ACK.ResourceSynced", "True", wait_periods=10)
        assert_not_terminal(ref)

        vpc_attachment = networkmanager_validator.get_vpc_attachment(attachment_id)
        assert resources.SubnetArn1 in vpc_attachment["SubnetArns"]
        assert resources.SubnetArn2 in vpc_attachment["SubnetArns"]
        assert len(vpc_attachment["SubnetArns"]) == 2
        assert vpc_attachment["Options"]["DnsSupport"] is True
        assert k8s.get_resource(ref)["spec"]["tags"] == INITIAL_TAGS

        # Tag APIs reject attachments that are not AVAILABLE. A tag-only
        # change sent during a subnet update must requeue, not go Terminal,
        # and apply once the attachment is AVAILABLE again.
        k8s.patch_custom_resource(ref, {"spec": {"subnetARNs": [resources.SubnetArn1]}})
        wait_for_attachment_not_available(networkmanager_client, attachment_id)
        k8s.patch_custom_resource(ref, {"spec": {"tags": TRANSITION_TAGS}})
        assert_not_terminal(ref)
        time.sleep(MODIFY_WAIT_AFTER_SECONDS)
        assert_not_terminal(ref)
        transition_tags = wait_for_attachment_tags(
            networkmanager_client,
            attachment_id,
            expected={"transitiontagkey": "transitiontagvalue"},
            absent=("initialtagkey",),
        )
        tags.assert_ack_system_tags(tags=transition_tags)
        tags.assert_equal_without_ack_tags(
            expected={"transitiontagkey": "transitiontagvalue"},
            actual=transition_tags,
        )
        assert k8s.wait_on_condition(ref, "ACK.ResourceSynced", "True", wait_periods=10)
        assert_not_terminal(ref)

        vpc_attachment = networkmanager_validator.get_vpc_attachment(attachment_id)
        assert vpc_attachment["SubnetArns"] == [resources.SubnetArn1]
        assert k8s.get_resource(ref)["spec"]["tags"] == TRANSITION_TAGS

        # Update tags only. This must route through TagResource/UntagResource
        # and must not call UpdateVpcAttachment, which has no Tags field.
        updates = {
            "spec": {"tags": [{"key": "updatedtagkey", "value": "updatedtagvalue"}]},
        }
        k8s.patch_custom_resource(ref, updates)
        updated_tags = wait_for_attachment_tags(
            networkmanager_client,
            attachment_id,
            expected={"updatedtagkey": "updatedtagvalue"},
            absent=("initialtagkey", "transitiontagkey"),
        )
        tags.assert_ack_system_tags(tags=updated_tags)
        tags.assert_equal_without_ack_tags(
            expected={"updatedtagkey": "updatedtagvalue"},
            actual=updated_tags,
        )
        assert k8s.wait_on_condition(ref, "ACK.ResourceSynced", "True", wait_periods=10)
        assert_not_terminal(ref)

        # Remove all user tags; system tags must persist.
        k8s.patch_custom_resource(ref, {"spec": {"tags": []}})
        remaining_tags = wait_for_attachment_tags(
            networkmanager_client,
            attachment_id,
            expected={},
            absent=("initialtagkey", "transitiontagkey", "updatedtagkey"),
        )
        tags.assert_ack_system_tags(tags=remaining_tags)
        tags.assert_equal_without_ack_tags(
            expected={},
            actual=remaining_tags,
        )
        assert k8s.wait_on_condition(ref, "ACK.ResourceSynced", "True", wait_periods=10)
        assert_not_terminal(ref)

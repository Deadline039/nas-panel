/*!
    \file    custom_hid_core.h
    \brief   definitions for HID core

    \version 2026-2-6, V3.0.3, firmware for GD32F30x
*/

/*
    Copyright (c) 2025, GigaDevice Semiconductor Inc.

    Redistribution and use in source and binary forms, with or without modification, 
are permitted provided that the following conditions are met:

    1. Redistributions of source code must retain the above copyright notice, this 
       list of conditions and the following disclaimer.
    2. Redistributions in binary form must reproduce the above copyright notice, 
       this list of conditions and the following disclaimer in the documentation 
       and/or other materials provided with the distribution.
    3. Neither the name of the copyright holder nor the names of its contributors 
       may be used to endorse or promote products derived from this software without 
       specific prior written permission.

    THIS SOFTWARE IS PROVIDED BY THE COPYRIGHT HOLDERS AND CONTRIBUTORS "AS IS" 
AND ANY EXPRESS OR IMPLIED WARRANTIES, INCLUDING, BUT NOT LIMITED TO, THE IMPLIED 
WARRANTIES OF MERCHANTABILITY AND FITNESS FOR A PARTICULAR PURPOSE ARE DISCLAIMED. 
IN NO EVENT SHALL THE COPYRIGHT HOLDER OR CONTRIBUTORS BE LIABLE FOR ANY DIRECT, 
INDIRECT, INCIDENTAL, SPECIAL, EXEMPLARY, OR CONSEQUENTIAL DAMAGES (INCLUDING, BUT 
NOT LIMITED TO, PROCUREMENT OF SUBSTITUTE GOODS OR SERVICES; LOSS OF USE, DATA, OR 
PROFITS; OR BUSINESS INTERRUPTION) HOWEVER CAUSED AND ON ANY THEORY OF LIABILITY, 
WHETHER IN CONTRACT, STRICT LIABILITY, OR TORT (INCLUDING NEGLIGENCE OR OTHERWISE) 
ARISING IN ANY WAY OUT OF THE USE OF THIS SOFTWARE, EVEN IF ADVISED OF THE POSSIBILITY 
OF SUCH DAMAGE.
*/

#ifndef CUSTOM_HID_CORE_H
#define CUSTOM_HID_CORE_H

#include "usbd_enum.h"
#include "usb_hid.h"
#include <stdbool.h>

#define DESC_LEN_REPORT           26U  /*!< report descriptor length */
#define DESC_LEN_CONFIG           41U  /*!< configuration descriptor length */
#define MAX_PERIPH_NUM            4U   /*!< maximum peripheral number */
#define USB_DATA_FRAME_SIZE       256U /*!< maximum usb frame size */
#define USB_DATA_PROTOCOL_VERSION 1U   /*!< Current frame protocol version */

typedef struct {
    uint8_t data[USB_DATA_FRAME_SIZE];
    uint8_t received[USB_DATA_FRAME_SIZE];
    uint8_t control[USB_DATA_FRAME_SIZE];
    uint8_t transmit[USB_DATA_FRAME_SIZE];
    volatile bool tx_busy;
    volatile bool rx_ready; /*!< A complete report is waiting for the task. */

    uint8_t reportID;   /*!< custom HID report id */
    uint8_t idle_state; /*!< HID device idle state */
    uint8_t protocol;   /*!< HID device protocol */
} custom_hid_handler;

#define USB_DATA_TYPE_REQUEST  0
#define USB_DATA_TYPE_RESPONSE 1
typedef struct __attribute__((packed)) {
    uint8_t version;
    uint8_t type;
    uint8_t reserved[1];
    uint32_t sequence;
    uint16_t length;
    uint8_t crc8;
    uint8_t payload[246];
} usb_data_frame_t;

typedef struct {
    void (*periph_config[MAX_PERIPH_NUM])(void);
} hid_fop_handler;

extern usb_desc custom_hid_desc;
extern usb_class custom_hid_class;

/* function declarations */
/* register HID interface operation functions */
uint8_t custom_hid_itfop_register(usb_dev *udev, hid_fop_handler *hid_fop);
/* send custom HID report */
uint8_t custom_hid_report_send(usb_dev *udev, uint8_t *report, uint16_t len);

/**
 * @brief Read a complete received report from a task critical section.
 * @param udev USB device.
 * @param report Destination report buffer.
 * @return True if a report is available, otherwise false.
 */
bool custom_hid_report_read(usb_dev *udev, usb_data_frame_t *report);

/**
 * @brief Return the number of in-flight OUT bytes buffered for an incomplete report.
 * @param udev USB device.
 * @return Buffered byte count in [0, USB_DATA_FRAME_SIZE).
 */
uint16_t custom_hid_rx_partial_count(const usb_dev *udev);

/**
 * @brief Reset an incomplete or stalled OUT reception from a task critical section.
 * @param udev USB device.
 */
void custom_hid_report_rx_reset(usb_dev *udev);

#endif /* CUSTOM_HID_CORE_H */
